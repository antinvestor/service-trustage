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
	"fmt"
	"time"

	"gorm.io/gorm"
)

const lockPollInterval = 200 * time.Millisecond

// Swap describes replacing Old with New on a live table.
type Swap struct {
	// LockKey is the pg_advisory_lock key that serialises concurrent runs.
	LockKey int64
	// New is the replacement index name.
	New string
	// Create is the full CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS
	// statement for New.
	Create string
	// Old is the index to drop once New is valid. Empty drops nothing.
	Old string
}

// Run builds New CONCURRENTLY before dropping Old CONCURRENTLY, so the
// table keeps accepting writes throughout. CONCURRENTLY cannot run inside a
// transaction, so each statement runs on its own. A failed concurrent build
// leaves an INVALID index, which is dropped and rebuilt on the next run.
//
// Concurrent runs (overlapping setup Jobs) are serialised with a session
// advisory lock held on one connection for the whole swap. The lock is
// polled with pg_try_advisory_lock rather than waited on: a session blocked
// inside pg_advisory_lock holds a snapshot, and CREATE INDEX CONCURRENTLY in
// the lock holder would wait for that snapshot forever.
//
// Index names are unqualified so they resolve through search_path; Frame's
// tenancy dialect schema-qualifies names in a way DROP INDEX rejects.
func (s Swap) Run(db *gorm.DB) error {
	ctx := db.Statement.Context
	if ctx == nil {
		ctx = context.Background()
	}

	return db.Connection(func(conn *gorm.DB) error {
		if err := lock(ctx, conn, s.LockKey); err != nil {
			return fmt.Errorf("lock %s migration: %w", s.New, err)
		}
		defer conn.Exec("SELECT pg_advisory_unlock(?)", s.LockKey)

		return s.swap(conn)
	})
}

func lock(ctx context.Context, conn *gorm.DB, key int64) error {
	for {
		var locked bool
		if err := conn.Raw("SELECT pg_try_advisory_lock(?)", key).Scan(&locked).Error; err != nil {
			return err
		}
		if locked {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(lockPollInterval):
		}
	}
}

func (s Swap) swap(db *gorm.DB) error {
	var invalid int64
	if err := db.Raw(
		`SELECT COUNT(*) FROM pg_index i
		   JOIN pg_class c ON c.oid = i.indexrelid
		  WHERE c.relname = ? AND c.relnamespace = current_schema()::regnamespace AND NOT i.indisvalid`,
		s.New,
	).Scan(&invalid).Error; err != nil {
		return fmt.Errorf("inspect %s: %w", s.New, err)
	}

	if invalid > 0 {
		if err := db.Exec("DROP INDEX CONCURRENTLY IF EXISTS " + s.New).Error; err != nil {
			return fmt.Errorf("drop invalid %s: %w", s.New, err)
		}
	}

	if err := db.Exec(s.Create).Error; err != nil {
		return fmt.Errorf("create %s: %w", s.New, err)
	}

	if s.Old != "" {
		if err := db.Exec("DROP INDEX CONCURRENTLY IF EXISTS " + s.Old).Error; err != nil {
			return fmt.Errorf("drop %s: %w", s.Old, err)
		}
	}

	return nil
}
