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

package pgindex_test

import (
	"context"
	"fmt"
	"sync"
	"time"

	"gorm.io/gorm"

	"github.com/antinvestor/service-trustage/pkg/pgindex"
)

// newIndexOID returns new_i's OID, or 0.
func (s *SwapSuite) newIndexOID(db *gorm.DB) uint32 {
	var row struct {
		OID uint32 `gorm:"column:oid"`
	}
	s.Require().NoError(db.Raw(
		"SELECT COALESCE((SELECT oid FROM pg_class WHERE relname = 'new_i'), 0) AS oid",
	).Scan(&row).Error)
	return row.OID
}

// recordSQL returns db with every executed statement recorded.
func recordSQL(db *gorm.DB) (*gorm.DB, func() []string) {
	var mu sync.Mutex
	var stmts []string
	rec := func(d *gorm.DB) {
		mu.Lock()
		stmts = append(stmts, d.Statement.SQL.String())
		mu.Unlock()
	}
	_ = db.Callback().Raw().After("gorm:raw").Register("test:record_raw", rec)
	_ = db.Callback().Query().After("gorm:query").Register("test:record_query", rec)
	return db, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), stmts...)
	}
}

// Another run's CREATE INDEX CONCURRENTLY is in progress (INVALID, listed in
// pg_stat_progress_create_index). A second run must wait for it: the build
// completes, its OID survives, and the second run issues no DROP of new_i.
func (s *SwapSuite) TestInProgressBuildIsWaitedForNotDropped() {
	for _, name := range s.targetSeq {
		s.Run(name, func() {
			direct := s.open(s.targets["direct"])
			s.seed(direct)

			tx := s.snapshotHolder()
			buildErr := make(chan error, 1)
			go func() {
				b, err := openDB(s.targets["direct"])
				if err != nil {
					buildErr <- err
					return
				}
				buildErr <- b.Exec(testSwap().Create).Error
			}()
			building := func() bool { return s.activeBuilds(direct) > 0 }
			s.Require().Eventually(building, 10*time.Second, 50*time.Millisecond)
			buildOID := s.newIndexOID(direct)
			s.Require().NotZero(buildOID)

			go func() {
				time.Sleep(3 * time.Second)
				tx.Rollback()
			}()

			db, stmts := recordSQL(s.open(s.targets[name]))
			sw := testSwap()
			sw.Timeout = 60 * time.Second
			s.Require().NoError(sw.Run(db))
			s.Require().NoError(<-buildErr, "the in-progress build must not be killed")

			s.Equal(buildOID, s.newIndexOID(direct), "the in-progress build's index must survive")
			for _, stmt := range stmts() {
				s.NotContains(stmt, "DROP INDEX CONCURRENTLY IF EXISTS new_i", "no DROP of the index being built")
			}
			s.assertSwapped(direct)
		})
	}
}

// Real shape (a partial unique index, like event_log and form_submissions):
// concurrent runs alongside app inserts never leave the table without a
// valid unique index, build new_i once, and cause no deadlocks.
func (s *SwapSuite) TestConcurrentPartialIndexKeepsCoverage() {
	sw := pgindex.Swap{
		New:     "new_i",
		Old:     "old_i",
		Create:  "CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS new_i ON swap_t (a, b) WHERE b IS NOT NULL AND b <> -1",
		Timeout: 120 * time.Second,
	}
	for _, name := range s.targetSeq {
		for rep := range 3 {
			s.Run(fmt.Sprintf("%s-%d", name, rep), func() {
				dsn := s.targets[name]
				direct := s.open(s.targets["direct"])
				s.seed(direct)
				deadlocks0 := s.deadlocks(direct)

				mon := newCoverageMonitor(s.open(s.targets["direct"]))
				stop := make(chan struct{})
				var bg sync.WaitGroup
				for w := range concurrentRuns {
					bg.Add(1)
					go func() {
						defer bg.Done()
						appTraffic(dsn, w, stop)
					}()
				}

				errs := runSwaps(sw, dsn, concurrentRuns)
				close(stop)
				bg.Wait()
				samples, gaps, builds := mon.stop()

				for i, err := range errs {
					s.Require().NoError(err, "run %d", i)
				}
				s.Positive(samples)
				s.Zero(gaps, "the table must always have old_i or a valid new_i")
				s.Equal(1, builds, "new_i must be built exactly once")
				s.Zero(s.deadlocks(direct)-deadlocks0, "no deadlocks")
				s.assertSwapped(direct)
			})
		}
	}
}

// runSwaps runs n copies of sw through dsn at once.
func runSwaps(sw pgindex.Swap, dsn string, n int) []error {
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			db, err := openDB(dsn)
			if err != nil {
				errs[i] = err
				return
			}
			errs[i] = sw.Run(db)
		}()
	}
	wg.Wait()
	return errs
}

func (s *SwapSuite) deadlocks(db *gorm.DB) int64 {
	var n int64
	s.Require().NoError(db.Raw(
		"SELECT deadlocks FROM pg_stat_database WHERE datname = current_database()").Scan(&n).Error)
	return n
}

// coverageMonitor samples whether swap_t has old_i or a valid new_i, and
// which new_i OIDs appear.
type coverageMonitor struct {
	done    chan struct{}
	wg      sync.WaitGroup
	samples int
	gaps    int
	oids    map[uint32]bool
}

func newCoverageMonitor(db *gorm.DB) *coverageMonitor {
	m := &coverageMonitor{done: make(chan struct{}), oids: map[uint32]bool{}}
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		for {
			select {
			case <-m.done:
				return
			default:
			}
			var r struct {
				Covered bool   `gorm:"column:covered"`
				NewOID  uint32 `gorm:"column:new_oid"`
			}
			err := db.Raw(`SELECT EXISTS (SELECT 1 FROM pg_class WHERE relname = 'old_i')
			     OR EXISTS (SELECT 1 FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
			                 WHERE c.relname = 'new_i' AND i.indisvalid) AS covered,
			     COALESCE((SELECT oid FROM pg_class WHERE relname = 'new_i'), 0) AS new_oid`).Scan(&r).Error
			if err != nil {
				continue
			}
			m.samples++
			if !r.Covered {
				m.gaps++
			}
			if r.NewOID != 0 {
				m.oids[r.NewOID] = true
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()
	return m
}

func (m *coverageMonitor) stop() (int, int, int) {
	close(m.done)
	m.wg.Wait()
	return m.samples, m.gaps, len(m.oids)
}

// A lease left by a crashed run expires; a later run takes over.
func (s *SwapSuite) TestExpiredLeaseIsTakenOver() {
	direct := s.open(s.targets["direct"])
	s.seed(direct)
	sw := testSwap()
	s.Require().NoError(direct.Exec(pgindex.LeaseTableDDL).Error)
	s.seedLease(direct, "crashed", "now() - interval '1 second'")

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	s.Require().NoError(sw.Run(s.open(s.targets["pgbouncer-transaction"]).WithContext(ctx)))
	s.assertSwapped(direct)
}

// A live lease held by another run makes this run wait, then fail clearly
// when its own timeout ends, without touching either index.
func (s *SwapSuite) TestLiveLeaseHolderIsWaitedFor() {
	direct := s.open(s.targets["direct"])
	s.seed(direct)
	s.Require().NoError(direct.Exec(pgindex.LeaseTableDDL).Error)
	s.seedLease(direct, "other", "now() + interval '1 hour'")
	defer direct.Exec("DELETE FROM pgindex_leases")

	sw := testSwap()
	sw.Timeout = 2 * time.Second
	err := sw.Run(s.open(s.targets["pgbouncer-transaction"]))
	s.Require().Error(err)
	s.Contains(err.Error(), "another run")
	s.True(s.index(direct, "old_i").Exists)
	s.False(s.index(direct, "new_i").Exists)
}

// Without track_activities the build state cannot be read, so an INVALID
// new index is never dropped automatically: Run fails clearly and leaves
// both indexes alone.
func (s *SwapSuite) TestTrackActivitiesOffNeverDropsInvalidIndex() {
	direct := s.open(s.targets["direct"])
	s.seed(direct)
	s.Require().NoError(direct.Exec("CREATE UNIQUE INDEX new_i ON swap_t (a, b)").Error)
	s.Require().NoError(direct.Exec(
		"UPDATE pg_index SET indisvalid = false WHERE indexrelid = 'new_i'::regclass").Error)
	oid := s.newIndexOID(direct)

	s.Require().NoError(direct.Exec("ALTER DATABASE " + dbName + " SET track_activities = off").Error)
	defer direct.Exec("ALTER DATABASE " + dbName + " RESET track_activities")

	// A fresh connection picks up the per-database setting.
	sw := testSwap()
	sw.Timeout = 10 * time.Second
	err := sw.Run(s.open(s.targets["direct"]))
	s.Require().Error(err)
	s.Contains(err.Error(), "track_activities")
	s.Equal(oid, s.newIndexOID(direct), "the INVALID index must not be dropped")
	s.True(s.index(direct, "old_i").Exists)
}

func (s *SwapSuite) seedLease(db *gorm.DB, holder, expires string) {
	s.Require().NoError(db.Exec(
		"INSERT INTO pgindex_leases (name, holder, expires_at) VALUES ('new_i', ?, "+expires+")"+
			" ON CONFLICT (name) DO UPDATE SET holder = EXCLUDED.holder, expires_at = EXCLUDED.expires_at",
		holder,
	).Error)
}

// Overlapping first runs on a fresh database race to create pgindex_leases.
// Concurrent CREATE TABLE IF NOT EXISTS can fail with 42710 or 23505 on the
// table's row type; every run must still succeed.
func (s *SwapSuite) TestConcurrentFirstRunsCreateTheLeaseTable() {
	const iterations = 20
	for _, name := range s.targetSeq {
		s.Run(name, func() {
			direct := s.open(s.targets["direct"])
			for it := range iterations {
				s.resetDDLTable(direct)
				for i, err := range s.simultaneousRuns(name, ddlSwap(), 8) {
					s.Require().NoError(err, "iteration %d run %d", it, i)
				}
			}
		})
	}
}

func ddlSwap() pgindex.Swap {
	return pgindex.Swap{
		New:     "ddl_new",
		Old:     "ddl_old",
		Create:  "CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS ddl_new ON ddl_t (a, b)",
		Timeout: 60 * time.Second,
	}
}

// resetDDLTable drops the lease table and recreates a small table with the
// old index only.
func (s *SwapSuite) resetDDLTable(db *gorm.DB) {
	for _, stmt := range []string{
		"DROP TABLE IF EXISTS pgindex_leases",
		"DROP TABLE IF EXISTS ddl_t",
		"CREATE TABLE ddl_t (a int, b int)",
		"INSERT INTO ddl_t SELECT g, g FROM generate_series(1, 100) g",
		"CREATE UNIQUE INDEX ddl_old ON ddl_t (a)",
	} {
		s.Require().NoError(db.Exec(stmt).Error, stmt)
	}
}

// simultaneousRuns opens n connections to the target, starts n runs of sw
// at the same instant, and closes the connections afterwards.
func (s *SwapSuite) simultaneousRuns(target string, sw pgindex.Swap, n int) []error {
	dbs := make([]*gorm.DB, n)
	for i := range dbs {
		dbs[i] = s.open(s.targets[target])
	}
	defer func() {
		for _, db := range dbs {
			if sqlDB, err := db.DB(); err == nil {
				_ = sqlDB.Close()
			}
		}
	}()

	start := make(chan struct{})
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs[i] = sw.Run(dbs[i])
		}()
	}
	close(start)
	wg.Wait()
	return errs
}
