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
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pitabwire/util"
	"gorm.io/gorm"
)

const (
	// DefaultTimeout bounds one Run when Swap.Timeout is zero. Building a
	// unique index CONCURRENTLY on a large table can take a while.
	DefaultTimeout = 30 * time.Minute

	// TimeoutEnv overrides DefaultTimeout at call sites that use
	// TimeoutFromEnv, as a Go duration ("45m").
	TimeoutEnv = "MIGRATION_INDEX_SWAP_TIMEOUT"

	// LeaseTableDDL creates the table that serialises swaps. It holds
	// migration bookkeeping only, no tenant data.
	LeaseTableDDL = "CREATE TABLE IF NOT EXISTS pgindex_leases (" +
		"name text PRIMARY KEY, holder text NOT NULL, expires_at timestamptz NOT NULL)"

	// leaseMargin keeps a lease alive past its holder's own deadline, so a
	// lease never expires while its holder can still run statements.
	leaseMargin = 2 * time.Minute

	// leftoverConfirmDelay separates the two observations needed before an
	// INVALID index with no build in progress is treated as a leftover.
	leftoverConfirmDelay = time.Second

	releaseTimeout  = 10 * time.Second
	maxErrorRetries = 8
	minBackoff      = 100 * time.Millisecond
	maxBackoff      = 3 * time.Second
	backoffFactor   = 2
	jitterDivisor   = 2 // jitter up to d/2
	holderIDBytes   = 12
)

// Swap describes replacing Old with New on a live table.
type Swap struct {
	// New is the replacement index name. It also names the lease.
	New string
	// Create is the full CREATE [UNIQUE] INDEX CONCURRENTLY IF NOT EXISTS
	// statement for New.
	Create string
	// Old is the index to drop once New is valid. Empty drops nothing.
	Old string
	// Timeout bounds the whole Run, including waiting for another run;
	// zero means DefaultTimeout.
	Timeout time.Duration
}

// TimeoutFromEnv returns the duration in TimeoutEnv, or DefaultTimeout when
// it is unset. A value that does not parse or is not positive is logged and
// DefaultTimeout is used.
func TimeoutFromEnv(ctx context.Context) time.Duration {
	if ctx == nil {
		ctx = context.Background()
	}
	raw := os.Getenv(TimeoutEnv)
	if raw == "" {
		return DefaultTimeout
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		util.Log(ctx).WithError(err).Warn("invalid index swap timeout; using the default",
			"env", TimeoutEnv, "value", raw, "default", DefaultTimeout.String())
		return DefaultTimeout
	}
	return d
}

// Run builds New CONCURRENTLY, waits until it is VALID, and only then drops
// Old CONCURRENTLY, so the table keeps accepting writes and always has one
// of the two unique indexes.
//
// Only one run swaps a given index at a time. Runs serialise on a row in
// pgindex_leases, taken with a single upsert. That works through PgBouncer
// transaction pooling, where a session advisory lock does not, because
// consecutive statements may run on different backends. A run that finds
// the lease held waits for it, with jittered backoff, and then usually finds
// the swap already done. A lease outlives its holder's deadline by
// leaseMargin, so an expired lease means its holder has stopped (crashed or
// timed out) and the lease is taken over. The exception is a holder process
// frozen for longer than leaseMargin past its deadline, which could resume
// alongside the new holder. Coverage still holds then: neither run drops
// Old until it has just read New as VALID, and neither drops New unless it
// is INVALID with no build in progress on two reads apart.
//
// A crashed holder blocks the next run until its lease expires, at most
// Timeout + leaseMargin; that run then proceeds. Callers should cancel the
// context on SIGTERM so a stopping Job releases its lease at once.
//
// pg_stat_progress_create_index only shows builds by the caller's own role
// (or to members of pg_read_all_stats). All runs must therefore use the
// same migration role, or a build by another role would look like a
// leftover.
//
// Under the lease, the holder inspects New in one query (OID, validity, and
// whether pg_stat_progress_create_index lists a build of that OID):
//
//   - missing: create it;
//   - INVALID with a build in progress (an orphan build of a crashed holder,
//     still running on the server): wait;
//   - INVALID with no build, seen for the same OID twice at least
//     leftoverConfirmDelay apart: a failed build, so drop and rebuild it.
//     Progress reporting needs track_activities; when it is off the build
//     state is unknowable, so Run fails instead of dropping anything;
//   - VALID, confirmed by a fresh read immediately before: drop Old.
//
// Deadlocks, lock timeouts, serialization failures, cancellation by the
// server and catalog races are retried with backoff, up to maxErrorRetries.
//
// Run is bounded by Timeout and by the context on db; the deadline cancels
// the running statement on the server. On expiry Run returns an error
// naming the index and leaves Old in place. Server-side lock_timeout and
// statement_timeout are not set, because a session SET would leak to other
// clients through a transaction pooler.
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

	r := &runner{swap: s, db: db, ctx: ctx, timeout: timeout, holder: newHolderID()}
	if err := r.retry(func() (bool, error) { return true, db.Exec(LeaseTableDDL).Error }); err != nil {
		return err
	}
	if err := r.acquire(); err != nil {
		return err
	}
	defer r.release(parent)

	return r.retry(r.step)
}

type runner struct {
	swap    Swap
	db      *gorm.DB
	ctx     context.Context //nolint:containedctx // one Run's deadline, shared by its helpers
	timeout time.Duration
	holder  string

	leftoverOID  uint32
	leftoverSeen time.Time
}

// retry calls fn until it reports done, sleeping with backoff between calls.
// Retryable errors count against maxErrorRetries; waiting does not.
func (r *runner) retry(fn func() (bool, error)) error {
	backoff := minBackoff
	errorRetries := 0
	var lastErr error
	for {
		done, err := fn()
		switch {
		case err == nil && done:
			return nil
		case err == nil:
		case r.ctx.Err() != nil:
		case !retryable(err):
			return fmt.Errorf("swap index %s: %w", r.swap.New, err)
		default:
			errorRetries++
			lastErr = err
			if errorRetries > maxErrorRetries {
				return fmt.Errorf("swap index %s: gave up after %d retries: %w", r.swap.New, maxErrorRetries, err)
			}
		}

		if sleepErr := r.sleep(backoff); sleepErr != nil {
			return r.timeoutError(lastErr)
		}
		backoff = min(backoff*backoffFactor, maxBackoff)
	}
}

func (r *runner) timeoutError(lastErr error) error {
	if lastErr != nil {
		return fmt.Errorf("swap index %s: not done within %s: %w",
			r.swap.New, r.timeout, errors.Join(r.ctx.Err(), lastErr))
	}
	return fmt.Errorf("swap index %s: not done within %s: %w", r.swap.New, r.timeout, r.ctx.Err())
}

// sleep waits d plus up to 50% jitter, or until the run's deadline.
func (r *runner) sleep(d time.Duration) error {
	if n, err := rand.Int(rand.Reader, big.NewInt(int64(d/jitterDivisor)+1)); err == nil {
		d += time.Duration(n.Int64())
	}
	select {
	case <-r.ctx.Done():
		return r.ctx.Err()
	case <-time.After(d):
		return nil
	}
}

func (r *runner) acquire() error {
	ttl := r.timeout + leaseMargin
	waited := false
	err := r.retry(func() (bool, error) {
		var got []string
		if err := r.db.Raw(
			`INSERT INTO pgindex_leases (name, holder, expires_at)
			 VALUES (?, ?, now() + make_interval(secs => ?))
			 ON CONFLICT (name) DO UPDATE SET holder = EXCLUDED.holder, expires_at = EXCLUDED.expires_at
			  WHERE pgindex_leases.expires_at < now()
			 RETURNING holder`,
			r.swap.New, r.holder, ttl.Seconds(),
		).Scan(&got).Error; err != nil {
			return false, fmt.Errorf("take lease: %w", err)
		}
		if len(got) == 0 {
			waited = true
			return false, nil
		}
		return true, nil
	})
	if err != nil && waited && r.ctx.Err() != nil {
		return fmt.Errorf("swap index %s: another run holds the swap and did not finish within %s: %w",
			r.swap.New, r.timeout, r.ctx.Err())
	}
	return err
}

// release drops the lease even when the run's deadline has passed.
func (r *runner) release(parent context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), releaseTimeout)
	defer cancel()
	err := r.db.WithContext(ctx).Exec(
		"DELETE FROM pgindex_leases WHERE name = ? AND holder = ?", r.swap.New, r.holder).Error
	if err != nil {
		util.Log(parent).WithError(err).Warn("could not release index swap lease; it expires on its own",
			"index", r.swap.New, "holder", r.holder, "expires_after", (r.timeout + leaseMargin).String())
	}
}

// step moves the swap one stage forward. It reports done once New is valid
// and Old is gone.
func (r *runner) step() (bool, error) {
	st, err := r.state()
	if err != nil {
		return false, err
	}

	switch {
	case !st.Exists:
		if err = r.db.Exec(r.swap.Create).Error; err != nil {
			return false, fmt.Errorf("create: %w", err)
		}
		return false, nil
	case st.Valid:
		return r.dropOldIfStillValid()
	case st.Building:
		r.leftoverOID = 0
		return false, nil
	default:
		return false, r.dropLeftover(st.OID)
	}
}

// dropLeftover drops an INVALID index with no build in progress, once the
// same OID has been seen that way twice, leftoverConfirmDelay apart.
func (r *runner) dropLeftover(oid uint32) error {
	tracking, err := r.trackActivities()
	if err != nil {
		return err
	}
	if !tracking {
		return fmt.Errorf("%s is INVALID and track_activities is off, so an in-progress build cannot be "+
			"ruled out; drop it by hand once no build is running: %w", r.swap.New, errUnsafe)
	}

	if r.leftoverOID != oid {
		r.leftoverOID, r.leftoverSeen = oid, time.Now()
		return nil
	}
	if time.Since(r.leftoverSeen) < leftoverConfirmDelay {
		return nil
	}

	st, err := r.state()
	if err != nil || st.OID != oid || st.Valid || st.Building {
		r.leftoverOID = 0
		return err
	}
	if err = r.db.Exec("DROP INDEX CONCURRENTLY IF EXISTS " + r.swap.New).Error; err != nil {
		return fmt.Errorf("drop invalid leftover: %w", err)
	}
	r.leftoverOID = 0
	return nil
}

func (r *runner) dropOldIfStillValid() (bool, error) {
	if r.swap.Old == "" {
		return true, nil
	}
	st, err := r.state()
	if err != nil || !st.Valid {
		return false, err
	}
	if err = r.db.Exec("DROP INDEX CONCURRENTLY IF EXISTS " + r.swap.Old).Error; err != nil {
		return false, fmt.Errorf("drop %s: %w", r.swap.Old, err)
	}
	return true, nil
}

var errUnsafe = errors.New("refusing to drop an index that may be under construction")

type indexState struct {
	Exists   bool
	OID      uint32
	Valid    bool
	Building bool
}

// state reads New's OID, validity and build progress in one statement.
func (r *runner) state() (indexState, error) {
	var rows []struct {
		OID      uint32 `gorm:"column:oid"`
		Valid    bool   `gorm:"column:valid"`
		Building bool   `gorm:"column:building"`
	}
	if err := r.db.Raw(
		`SELECT c.oid AS oid, i.indisvalid AS valid,
		        EXISTS (SELECT 1 FROM pg_stat_progress_create_index p WHERE p.index_relid = c.oid) AS building
		   FROM pg_index i
		   JOIN pg_class c ON c.oid = i.indexrelid
		  WHERE c.relname = ? AND c.relnamespace = current_schema()::regnamespace`,
		r.swap.New,
	).Scan(&rows).Error; err != nil {
		return indexState{}, fmt.Errorf("inspect: %w", err)
	}
	if len(rows) == 0 {
		return indexState{}, nil
	}
	return indexState{Exists: true, OID: rows[0].OID, Valid: rows[0].Valid, Building: rows[0].Building}, nil
}

func (r *runner) trackActivities() (bool, error) {
	var on bool
	if err := r.db.Raw("SELECT current_setting('track_activities')::bool").Scan(&on).Error; err != nil {
		return false, fmt.Errorf("read track_activities: %w", err)
	}
	return on, nil
}

func newHolderID() string {
	b := make([]byte, holderIDBytes)
	_, _ = rand.Read(b)
	host, _ := os.Hostname()
	return host + "/" + hex.EncodeToString(b)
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
		"42P07", // duplicate_table: races on the catalog entry
		"42710", // duplicate_object: racing CREATE TABLE IF NOT EXISTS on its row type
		"23505", // unique_violation on pg_class / pg_type during that race
		"42704": // undefined_object: dropped between inspect and act
		return true
	}
	return false
}
