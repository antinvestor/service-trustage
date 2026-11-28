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

//nolint:testpackage // package-local migration tests exercise unexported helpers intentionally.
package repository

import (
	"context"
	"testing"

	"github.com/pitabwire/frame/v3/datastore"
	datastoremanager "github.com/pitabwire/frame/v3/datastore/manager"
	"github.com/pitabwire/frame/v3/datastore/pool"
	"github.com/pitabwire/frame/v3/frametests"
	"github.com/pitabwire/frame/v3/frametests/definition"
	"github.com/pitabwire/frame/v3/frametests/deps/testpostgres"
	"github.com/pitabwire/frame/v3/security"
	"github.com/stretchr/testify/suite"

	"github.com/antinvestor/service-trustage/apps/default/service/models"
)

// EventLogMigrateSuite upgrades an event_log table shaped like v0.6.3 (the
// NULL-only unique index, keyless rows stored as empty strings) through Migrate.
type EventLogMigrateSuite struct {
	frametests.FrameBaseTestSuite

	dbPool pool.Pool
	mgr    datastore.Manager
}

func TestEventLogMigrateSuite(t *testing.T) { suite.Run(t, new(EventLogMigrateSuite)) }

func (s *EventLogMigrateSuite) SetupSuite() {
	s.InitResourceFunc = func(_ context.Context) []definition.TestResource {
		return []definition.TestResource{testpostgres.New()}
	}
	s.FrameBaseTestSuite.SetupSuite()

	ctx := context.Background()
	p := pool.NewPool(ctx)
	s.Require().NoError(p.AddConnection(ctx,
		pool.WithConnection(string(s.Resources()[0].GetDS(ctx)), false),
		pool.WithPreparedStatements(false),
	))
	s.dbPool = p

	mgr, err := datastoremanager.NewManager(ctx)
	s.Require().NoError(err)
	mgr.AddPool(ctx, datastore.DefaultPoolName, p)
	s.mgr = mgr
}

func (s *EventLogMigrateSuite) TearDownSuite() {
	if s.dbPool != nil {
		s.dbPool.Close(context.Background())
	}
	s.FrameBaseTestSuite.TearDownSuite()
}

func (s *EventLogMigrateSuite) partitionCtx(partitionID string) context.Context {
	c := &security.AuthenticationClaims{TenantID: "t1", PartitionID: partitionID}
	c.Subject = "migrate-test"
	return c.ClaimsToContext(context.Background())
}

func (s *EventLogMigrateSuite) indexDef(name string) string {
	var def string
	s.Require().NoError(s.dbPool.DB(context.Background(), true).Raw(
		"SELECT COALESCE((SELECT indexdef FROM pg_indexes WHERE tablename = 'event_log' AND indexname = ?), '')",
		name,
	).Scan(&def).Error)
	return def
}

const legacyEventInsert = `INSERT INTO event_log
	(id, tenant_id, partition_id, event_type, idempotency_key, payload, created_at, modified_at)
	VALUES (?, 't1', ?, 'webhook.received', ?, '{}', now(), now())`

// seedLegacySchema recreates event_log as v0.6.3 left it.
func (s *EventLogMigrateSuite) seedLegacySchema() {
	db := s.dbPool.DB(context.Background(), false)
	s.Require().NoError(db.Exec("DROP TABLE IF EXISTS event_log CASCADE").Error)
	s.Require().NoError(db.AutoMigrate(&models.EventLog{}))
	s.Require().NoError(db.Exec(
		`CREATE UNIQUE INDEX idx_el_idempotency_tenant ON event_log (tenant_id, partition_id, idempotency_key)
		 WHERE idempotency_key IS NOT NULL AND deleted_at IS NULL`,
	).Error)
	for _, row := range []struct{ id, partition, key string }{
		{"legacy-keyless-p1", "p1", ""},
		{"legacy-keyless-p2", "p2", ""},
		{"legacy-keyed", "p1", "key-a"},
	} {
		s.Require().NoError(db.Exec(legacyEventInsert, row.id, row.partition, row.key).Error)
	}
}

func (s *EventLogMigrateSuite) TestMigrate_UpgradesLegacyIdempotencyIndex() {
	s.seedLegacySchema()
	ctx := context.Background()

	s.Require().NoError(Migrate(ctx, s.mgr))
	// A second run (every setup Job runs it) must be a no-op.
	s.Require().NoError(Migrate(ctx, s.mgr))

	db := s.dbPool.DB(ctx, true)

	var emptyKeys, nullKeys int64
	s.Require().NoError(db.Raw("SELECT COUNT(*) FROM event_log WHERE idempotency_key = ''").Scan(&emptyKeys).Error)
	s.Require().NoError(db.Raw("SELECT COUNT(*) FROM event_log WHERE idempotency_key IS NULL").Scan(&nullKeys).Error)
	s.Equal(int64(0), emptyKeys, "empty keys must be converted to NULL")
	s.Equal(int64(2), nullKeys)

	s.Empty(s.indexDef("idx_el_idempotency_tenant"), "the v0.6 index must be dropped")
	def := s.indexDef("idx_el_idempotency_key")
	s.Contains(def, "UNIQUE")
	s.Contains(def, "<> ''", "the replacement index must also skip empty keys")

	repo := NewEventLogRepository(s.dbPool)
	tests := []struct {
		name      string
		partition string
		key       string
		wantErr   bool
	}{
		{name: "keyless event beside a legacy keyless row", partition: "p1"},
		{name: "another keyless event in the same partition", partition: "p1"},
		{name: "new key", partition: "p1", key: "key-b"},
		{name: "legacy key reused in the same partition is rejected", partition: "p1", key: "key-a", wantErr: true},
		{name: "legacy key in another partition", partition: "p2", key: "key-a"},
	}
	for _, tc := range tests {
		s.Run(tc.name, func() {
			err := repo.Create(s.partitionCtx(tc.partition), &models.EventLog{
				EventType:      "webhook.received",
				IdempotencyKey: tc.key,
				Payload:        "{}",
			})
			if tc.wantErr {
				s.Require().Error(err)
				return
			}
			s.Require().NoError(err)
		})
	}
}
