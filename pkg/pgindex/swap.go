// Copyright 2023-2026 Ant Investor Ltd
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package pgindex replaces PostgreSQL indexes online during migrations.
package pgindex

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

const (
	// DefaultTimeout bounds one Run when Swap.Timeout is zero.
	DefaultTimeout = 10 * time.Minute

	maxErrorRetries = 8
	minBackoff      = 100 * time.Millisecond
	maxBackoff      = 3 * time.Second
	backoffFactor   = 2
)

// Swap describes replacing Old with New on a live table.
type Swap struct {
	// New is the replacement index name.
	New string
	// Create is the full CREATE [UNIQUE] INDEX CONCURRENTLY IF NOT EXISTS
	// statement for New.
	Create string
	// Old is the index to drop once New is valid. Empty drops nothing.
	Old string
	// Timeout bounds the whole Run; zero means DefaultTimeout.
	Timeout time.Duration
}

// Run builds New CONCURRENTLY, waits until it is VALID, and only then
// drops Old CONCURRENTLY, so the table keeps accepting writes and stays
// covered by a unique index throughout.
//
// Run keeps no session state: no advisory lock and no SET. Each statement
// stands alone, so it is correct through PgBouncer transaction pooling,
// where consecutive statements may run on different backends. Concurrent
// runs (overlapping setup Jobs) converge instead of serialising:
//
//   - CREATE ... IF NOT EXISTS returns at once when another run's build
//     has already created the catalog entry.
//   - An INVALID New that a run is still building
//     (pg_stat_progress_create_index) is waited for.
//   - An INVALID New that nothing is building is a leftover of a failed
//     build, and is dropped and rebuilt.
//   - Deadlocks, lock timeouts, serialization failures and races on the
//     catalog entry are retried with backoff, up to maxErrorRetries.
//
// Run is bounded by Timeout and by the context on db; when either ends it
// returns an error naming the index, and Old is left in place. Server-side
// lock_timeout and statement_timeout are not set, because a session SET
// would leak to other clients through a transaction pooler; the context
// deadline cancels the running statement instead.
//
// Index names are unqualified so they resolve through search_path; Frame's
// tenancy dialect schema-qualifies names in a way DROP INDEX rejects.
func (s Swap) Run(db *gorm.DB) error {
	parent := db.Statement.Context
	if parent == nil {
		parent = context.Background()
	}
	timeout := s.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	db = db.WithContext(ctx)

	backoff := minBackoff
	errorRetries := 0
	var lastErr error
	for {
		done, err := s.step(db)
		switch {
		case err == nil && done:
			return nil
		case err == nil:
			// Waiting for another run's build: does not count as a failure.
		case ctx.Err() != nil:
			// The statement failed because the deadline cancelled it.
		case !retryable(err):
			return fmt.Errorf("swap index %s: %w", s.New, err)
		default:
			errorRetries++
			lastErr = err
			if errorRetries > maxErrorRetries {
				return fmt.Errorf("swap index %s: gave up after %d retries: %w", s.New, maxErrorRetries, err)
			}
		}

		select {
		case <-ctx.Done():
			if lastErr != nil {
				return fmt.Errorf("swap index %s: not done within %s: %w",
					s.New, timeout, errors.Join(ctx.Err(), lastErr))
			}
			return fmt.Errorf("swap index %s: not done within %s: %w", s.New, timeout, ctx.Err())
		case <-time.After(backoff):
		}
		backoff = min(backoff*backoffFactor, maxBackoff)
	}
}

// step moves the swap one stage forward. It reports done once New is valid
// and Old is gone.
func (s Swap) step(db *gorm.DB) (bool, error) {
	st, err := s.state(db)
	if err != nil {
		return false, err
	}

	switch {
	case !st.Exists:
		if err = db.Exec(s.Create).Error; err != nil {
			return false, fmt.Errorf("create: %w", err)
		}
		// Re-inspect on the next step: IF NOT EXISTS may have skipped a
		// concurrent build that is not valid yet.
		return false, nil
	case !st.Valid && st.Building:
		return false, nil
	case !st.Valid:
		if err = db.Exec("DROP INDEX CONCURRENTLY IF EXISTS " + s.New).Error; err != nil {
			return false, fmt.Errorf("drop invalid leftover: %w", err)
		}
		return false, nil
	default:
		if err = s.dropOld(db); err != nil {
			return false, err
		}
		return true, nil
	}
}

func (s Swap) dropOld(db *gorm.DB) error {
	if s.Old == "" {
		return nil
	}
	if err := db.Exec("DROP INDEX CONCURRENTLY IF EXISTS " + s.Old).Error; err != nil {
		return fmt.Errorf("drop %s: %w", s.Old, err)
	}
	return nil
}

type indexState struct {
	Exists   bool
	Valid    bool
	Building bool
}

func (s Swap) state(db *gorm.DB) (indexState, error) {
	var rows []struct {
		OID   uint32
		Valid bool
	}
	if err := db.Raw(
		`SELECT c.oid AS oid, i.indisvalid AS valid
		   FROM pg_index i
		   JOIN pg_class c ON c.oid = i.indexrelid
		  WHERE c.relname = ? AND c.relnamespace = current_schema()::regnamespace`,
		s.New,
	).Scan(&rows).Error; err != nil {
		return indexState{}, fmt.Errorf("inspect: %w", err)
	}
	if len(rows) == 0 {
		return indexState{}, nil
	}

	st := indexState{Exists: true, Valid: rows[0].Valid}
	if !st.Valid {
		if err := db.Raw(
			"SELECT EXISTS (SELECT 1 FROM pg_stat_progress_create_index WHERE index_relid = ?)",
			rows[0].OID,
		).Scan(&st.Building).Error; err != nil {
			return indexState{}, fmt.Errorf("inspect build progress: %w", err)
		}
	}
	return st, nil
}

// retryable reports errors a concurrent run or ordinary traffic can cause.
func retryable(err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	switch pgErr.Code {
	case "40P01", // deadlock_detected
		"55P03", // lock_not_available
		"40001", // serialization_failure
		"57014", // query_canceled (server statement_timeout)
		"42P07", // duplicate_table: two builds raced on the catalog entry
		"23505", // unique_violation on pg_class during that race
		"42704": // undefined_object: dropped under us between inspect and act
		return true
	}
	return false
}
