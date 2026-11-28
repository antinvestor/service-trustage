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
	"net"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/suite"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/antinvestor/service-trustage/pkg/pgindex"
)

const (
	postgresImage  = "postgres:16"
	pgbouncerImage = "edoburu/pgbouncer:v1.26.1-p0"
	dbName         = "swap"
	dbUser         = "swap"
	dbPassword     = "swap-secret"
	concurrentRuns = 4
	tableRows      = 200000
)

// SwapSuite runs index swaps against Postgres directly and through PgBouncer
// in transaction pooling mode, where consecutive statements from one client
// may run on different server backends (as in the deployments).
type SwapSuite struct {
	suite.Suite

	nw        *testcontainers.DockerNetwork
	pg        *tcpostgres.PostgresContainer
	bouncer   testcontainers.Container
	targets   map[string]string // name -> DSN
	targetSeq []string
}

func TestSwapSuite(t *testing.T) {
	suite.Run(t, new(SwapSuite))
}

func (s *SwapSuite) SetupSuite() {
	ctx := context.Background()

	nw, err := network.New(ctx)
	s.Require().NoError(err)
	s.nw = nw

	pg, err := tcpostgres.Run(ctx, postgresImage,
		tcpostgres.WithDatabase(dbName),
		tcpostgres.WithUsername(dbUser),
		tcpostgres.WithPassword(dbPassword),
		network.WithNetwork([]string{"postgres"}, nw),
		testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").
			WithOccurrence(2).WithStartupTimeout(60*time.Second)),
	)
	s.Require().NoError(err)
	s.pg = pg

	direct, err := pg.ConnectionString(ctx, "sslmode=disable")
	s.Require().NoError(err)

	bouncer, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        pgbouncerImage,
			ExposedPorts: []string{"5432/tcp"},
			Networks:     []string{nw.Name},
			Env: map[string]string{
				"DATABASE_URL":      fmt.Sprintf("postgres://%s:%s@postgres:5432/%s", dbUser, dbPassword, dbName),
				"POOL_MODE":         "transaction",
				"AUTH_TYPE":         "scram-sha-256",
				"DEFAULT_POOL_SIZE": "20",
				"MAX_CLIENT_CONN":   "500",
			},
			WaitingFor: wait.ForListeningPort("5432/tcp").WithStartupTimeout(60 * time.Second),
		},
		Started: true,
	})
	s.Require().NoError(err)
	s.bouncer = bouncer

	host, err := bouncer.Host(ctx)
	s.Require().NoError(err)
	port, err := bouncer.MappedPort(ctx, "5432/tcp")
	s.Require().NoError(err)
	viaBouncer := fmt.Sprintf("postgres://%s:%s@%s/%s?sslmode=disable",
		dbUser, dbPassword, net.JoinHostPort(host, port.Port()), dbName)

	s.targets = map[string]string{"direct": direct, "pgbouncer-transaction": viaBouncer}
	s.targetSeq = []string{"direct", "pgbouncer-transaction"}
}

func (s *SwapSuite) TearDownSuite() {
	ctx := context.Background()
	if s.bouncer != nil {
		_ = s.bouncer.Terminate(ctx)
	}
	if s.pg != nil {
		_ = s.pg.Terminate(ctx)
	}
	if s.nw != nil {
		_ = s.nw.Remove(ctx)
	}
}

// open connects like the services do: simple protocol, which PgBouncer's
// transaction mode requires. gorm.Open does not dial, so it is safe to call
// from worker goroutines.
func openDB(dsn string) (*gorm.DB, error) {
	return gorm.Open(postgres.New(postgres.Config{DSN: dsn, PreferSimpleProtocol: true}),
		&gorm.Config{Logger: logger.Discard})
}

func (s *SwapSuite) open(dsn string) *gorm.DB {
	db, err := openDB(dsn)
	s.Require().NoError(err)
	return db
}

// appTraffic inserts rows through dsn until stop closes.
func appTraffic(dsn string, worker int, stop <-chan struct{}) {
	app, err := openDB(dsn)
	if err != nil {
		return
	}
	for i := 0; ; i++ {
		select {
		case <-stop:
			return
		default:
		}
		_ = app.Exec("INSERT INTO swap_t VALUES (?, ?)", tableRows+1+i*concurrentRuns+worker, 0).Error
	}
}

// concurrentSwaps runs n swaps through dsn at once.
func concurrentSwaps(dsn string, n int) []error {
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
			ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
			defer cancel()
			errs[i] = testSwap().Run(db.WithContext(ctx))
		}()
	}
	wg.Wait()
	return errs
}

func (s *SwapSuite) seed(db *gorm.DB) {
	for _, stmt := range []string{
		"DROP TABLE IF EXISTS swap_t",
		"CREATE TABLE swap_t (a int, b int)",
		fmt.Sprintf("INSERT INTO swap_t SELECT g, g FROM generate_series(1, %d) g", tableRows),
		"CREATE UNIQUE INDEX old_i ON swap_t (a)",
	} {
		s.Require().NoError(db.Exec(stmt).Error, stmt)
	}
}

func testSwap() pgindex.Swap {
	return pgindex.Swap{
		New:    "new_i",
		Create: "CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS new_i ON swap_t (a, b)",
		Old:    "old_i",
	}
}

type indexState struct {
	Exists bool
	Valid  bool
}

func (s *SwapSuite) index(db *gorm.DB, name string) indexState {
	var st struct {
		N     int64
		Valid bool
	}
	s.Require().NoError(db.Raw(
		`SELECT COUNT(*) AS n, COALESCE(bool_and(i.indisvalid), false) AS valid
		   FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
		  WHERE c.relname = ?`, name,
	).Scan(&st).Error)
	return indexState{Exists: st.N > 0, Valid: st.Valid}
}

func (s *SwapSuite) assertSwapped(db *gorm.DB) {
	s.Equal(indexState{Exists: true, Valid: true}, s.index(db, "new_i"), "new index must exist and be valid")
	s.False(s.index(db, "old_i").Exists, "old index must be dropped")

	var locks int64
	s.Require().NoError(db.Raw("SELECT COUNT(*) FROM pg_locks WHERE locktype = 'advisory'").Scan(&locks).Error)
	s.Zero(locks, "no advisory lock may be left behind")

	var leases int64
	s.Require().NoError(db.Raw(
		"SELECT COUNT(*) FROM pg_tables WHERE tablename = 'pgindex_leases'").Scan(&leases).Error)
	if leases > 0 {
		s.Require().NoError(db.Raw("SELECT COUNT(*) FROM pgindex_leases").Scan(&leases).Error)
		s.Zero(leases, "a finished swap must release its lease")
	}
}

func (s *SwapSuite) TestConcurrentRuns() {
	for _, name := range s.targetSeq {
		s.Run(name, func() {
			dsn := s.targets[name]
			s.seed(s.open(s.targets["direct"]))

			// App traffic through the same path while the swap runs.
			stop := make(chan struct{})
			var bg sync.WaitGroup
			for w := range concurrentRuns {
				bg.Add(1)
				go func() {
					defer bg.Done()
					appTraffic(dsn, w, stop)
				}()
			}

			errs := concurrentSwaps(dsn, concurrentRuns)
			close(stop)
			bg.Wait()

			for i, err := range errs {
				s.Require().NoError(err, "run %d via %s", i, name)
			}
			s.assertSwapped(s.open(s.targets["direct"]))
		})
	}
}

func (s *SwapSuite) TestRerunsAreQuickNoOps() {
	for _, name := range s.targetSeq {
		s.Run(name, func() {
			dsn := s.targets[name]
			s.seed(s.open(s.targets["direct"]))
			for i := range 5 {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				start := time.Now()
				err := testSwap().Run(s.open(dsn).WithContext(ctx))
				cancel()
				s.Require().NoError(err, "rerun %d", i)
				if i > 0 {
					s.Less(time.Since(start), 3*time.Second, "a rerun on a swapped table must be quick")
				}
			}
			s.assertSwapped(s.open(s.targets["direct"]))
		})
	}
}

func (s *SwapSuite) TestInvalidLeftoverIsRebuiltAndOldKeptUntilValid() {
	for _, name := range s.targetSeq {
		s.Run(name, func() {
			direct := s.open(s.targets["direct"])
			s.seed(direct)
			// A failed CREATE INDEX CONCURRENTLY leaves an INVALID index.
			s.Require().NoError(direct.Exec("CREATE UNIQUE INDEX new_i ON swap_t (a, b)").Error)
			s.Require().NoError(direct.Exec(
				"UPDATE pg_index SET indisvalid = false WHERE indexrelid = 'new_i'::regclass").Error)

			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			s.Require().NoError(testSwap().Run(s.open(s.targets[name]).WithContext(ctx)))
			s.assertSwapped(direct)
		})
	}
}

// A run that cannot finish in time fails with a clear error instead of
// hanging the setup Job. Its build is cancelled on the server, the old index
// stays, and a later run completes the swap.
func (s *SwapSuite) TestRunIsBoundedByItsTimeout() {
	for _, name := range s.targetSeq {
		s.Run(name, func() {
			direct := s.open(s.targets["direct"])
			s.seed(direct)

			// A REPEATABLE READ transaction keeps its snapshot open, so
			// CREATE INDEX CONCURRENTLY must wait for it.
			tx := s.snapshotHolder()
			defer tx.Rollback()

			sw := testSwap()
			sw.Timeout = 2 * time.Second
			start := time.Now()
			err := sw.Run(s.open(s.targets[name]))
			s.Require().Error(err)
			s.Contains(err.Error(), "new_i")
			s.Less(time.Since(start), 10*time.Second)

			s.Eventually(func() bool { return s.activeBuilds(direct) == 0 }, 5*time.Second, 100*time.Millisecond,
				"the build must be cancelled on the server, not left running")
			s.True(s.index(direct, "old_i").Exists, "the old index stays until the new one is valid")
			s.False(s.index(direct, "new_i").Valid)

			tx.Rollback()
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			s.Require().NoError(testSwap().Run(s.open(s.targets[name]).WithContext(ctx)))
			s.assertSwapped(direct)
		})
	}
}

// snapshotHolder opens a REPEATABLE READ transaction that holds a snapshot.
func (s *SwapSuite) snapshotHolder() *gorm.DB {
	tx := s.open(s.targets["direct"]).Begin()
	s.Require().NoError(tx.Exec("SET TRANSACTION ISOLATION LEVEL REPEATABLE READ").Error)
	s.Require().NoError(tx.Exec("SELECT count(*) FROM swap_t").Error)
	return tx
}

// activeBuilds counts index builds running on the server.
func (s *SwapSuite) activeBuilds(db *gorm.DB) int64 {
	var n int64
	s.Require().NoError(db.Raw("SELECT count(*) FROM pg_stat_progress_create_index").Scan(&n).Error)
	return n
}
