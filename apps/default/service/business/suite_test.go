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

//nolint:testpackage // package-local suite wires unexported business constructors and helpers intentionally.
package business

import (
	"context"
	"strings"
	"testing"

	"github.com/pitabwire/frame/v3/cache"
	"github.com/pitabwire/frame/v3/datastore/dialect"
	dialectpg "github.com/pitabwire/frame/v3/datastore/dialect/postgres"
	"github.com/pitabwire/frame/v3/datastore/pool"
	"github.com/pitabwire/frame/v3/frametests"
	"github.com/pitabwire/frame/v3/frametests/definition"
	"github.com/pitabwire/frame/v3/frametests/deps/testpostgres"
	"github.com/pitabwire/frame/v3/security"
	"github.com/pitabwire/frame/v3/tenancy"
	tenpg "github.com/pitabwire/frame/v3/tenancy/postgres"
	"github.com/stretchr/testify/suite"

	"github.com/antinvestor/service-trustage/apps/default/service/models"
	"github.com/antinvestor/service-trustage/apps/default/service/repository"
	"github.com/antinvestor/service-trustage/pkg/telemetry"
)

var businessTruncateTables = []string{ //nolint:gochecknoglobals // shared test fixture
	"event_log",
	"workflow_audit_events",
	"workflow_state_outputs",
	"workflow_state_executions",
	"workflow_signal_messages",
	"workflow_signal_waits",
	"workflow_scope_runs",
	"workflow_timers",
	"workflow_state_schemas",
	"workflow_instances",
	"workflow_definitions",
	"workflow_retry_policies",
	"trigger_bindings",
	"signal_routes",
	"schedule_definitions",
	"connector_configs",
	"connector_credentials",
	"connect_routes",
}

type BusinessSuite struct {
	frametests.FrameBaseTestSuite

	// dbPool runs queries under an unprivileged role so Postgres RLS
	// applies (mirrors production); adminPool is the container superuser
	// used for migration, RLS installation, grants, and truncation.
	dbPool    pool.Pool
	adminPool pool.Pool
	cache     cache.RawCache

	metrics *telemetry.Metrics

	eventRepo      repository.EventLogRepository
	auditRepo      repository.AuditEventRepository
	defRepo        repository.WorkflowDefinitionRepository
	schemaRepo     repository.SchemaRegistryRepository
	instanceRepo   repository.WorkflowInstanceRepository
	execRepo       repository.WorkflowExecutionRepository
	outputRepo     repository.WorkflowOutputRepository
	triggerRepo    repository.TriggerBindingRepository
	retryRepo      repository.RetryPolicyRepository
	scheduleRepo   repository.ScheduleRepository
	timerRepo      repository.WorkflowTimerRepository
	scopeRepo      repository.WorkflowScopeRunRepository
	signalWaitRepo repository.WorkflowSignalWaitRepository
	signalMsgRepo  repository.WorkflowSignalMessageRepository

	signalRouteRepo repository.SignalRouteRepository
}

func TestBusinessSuite(t *testing.T) {
	suite.Run(t, new(BusinessSuite))
}

func (s *BusinessSuite) SetupSuite() {
	s.InitResourceFunc = func(_ context.Context) []definition.TestResource {
		return []definition.TestResource{testpostgres.New()}
	}
	s.FrameBaseTestSuite.SetupSuite()

	ctx := context.Background()
	dsn := s.Resources()[0].GetDS(ctx)

	p := pool.NewPool(ctx)
	s.Require().NoError(p.AddConnection(ctx,
		pool.WithConnection(string(dsn), false),
		pool.WithPreparedStatements(false),
	))

	db := p.DB(ctx, false)
	s.Require().NoError(db.AutoMigrate(
		&models.EventLog{},
		&models.WorkflowAuditEvent{},
		&models.WorkflowStateOutput{},
		&models.WorkflowStateExecution{},
		&models.WorkflowScopeRun{},
		&models.WorkflowSignalWait{},
		&models.WorkflowSignalMessage{},
		&models.WorkflowTimer{},
		&models.WorkflowStateSchema{},
		&models.WorkflowInstance{},
		&models.WorkflowDefinition{},
		&models.WorkflowRetryPolicy{},
		&models.TriggerBinding{},
		&models.SignalRoute{},
		&models.ScheduleDefinition{},
		&models.ConnectorConfig{},
		&models.ConnectorCredential{},
		&models.ConnectRoute{},
	))
	s.Require().NoError(db.Exec(
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_cr_prefix_unique
		 ON connect_routes (prefix) WHERE deleted_at IS NULL`,
	).Error)
	s.Require().NoError(db.Exec(
		`CREATE UNIQUE INDEX IF NOT EXISTS uniq_workflow_state_schema
		 ON workflow_state_schemas (tenant_id, workflow_name, workflow_version, state, schema_type)`,
	).Error)
	s.Require().NoError(db.Exec(
		`CREATE UNIQUE INDEX IF NOT EXISTS uniq_workflow_instance_trigger_dedupe
		 ON workflow_instances (tenant_id, partition_id, workflow_name, workflow_version, trigger_event_id)
		 WHERE trigger_event_id IS NOT NULL AND trigger_event_id <> '' AND deleted_at IS NULL`,
	).Error)

	// Production installs RLS policies via pool.Migrate's tenancy hook;
	// this suite migrates with raw AutoMigrate, so install them explicitly.
	enrolled, err := tenancy.EnrolledModels(db, []any{
		&models.EventLog{},
		&models.WorkflowAuditEvent{},
		&models.WorkflowStateOutput{},
		&models.WorkflowStateExecution{},
		&models.WorkflowScopeRun{},
		&models.WorkflowSignalWait{},
		&models.WorkflowSignalMessage{},
		&models.WorkflowTimer{},
		&models.WorkflowStateSchema{},
		&models.WorkflowInstance{},
		&models.WorkflowDefinition{},
		&models.WorkflowRetryPolicy{},
		&models.TriggerBinding{},
		&models.SignalRoute{},
		&models.ScheduleDefinition{},
		&models.ConnectorConfig{},
		&models.ConnectorCredential{},
	})
	s.Require().NoError(err)
	s.Require().NoError(tenpg.New().Install(ctx, db, enrolled))

	// The testcontainer user is a superuser and bypasses RLS even with
	// FORCE, so repositories run through a second pool whose connections
	// drop to an unprivileged role (same pattern as frame's
	// tenancy/postgres provider tests).
	const rlsRole = "rls_test_user"
	s.Require().NoError(db.Exec(`DO $$ BEGIN
		IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = '` + rlsRole + `') THEN
			CREATE ROLE ` + rlsRole + ` NOLOGIN;
		END IF;
	END $$;`).Error)
	s.Require().NoError(db.Exec("GRANT USAGE ON SCHEMA public TO " + rlsRole).Error)
	s.Require().NoError(db.Exec(
		"GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO " + rlsRole,
	).Error)

	// Hook order matters: NewPool wires the tenancy GUC-push hook into the
	// adapter first; SET ROLE registers second so the policy check runs as
	// the restricted role with app.* vars already bound.
	scopedAdapter := dialectpg.New()
	scoped := pool.NewPool(ctx, pool.WithDialectAdapter(scopedAdapter))
	s.Require().NoError(scopedAdapter.RegisterAcquireHook(
		func(hookCtx context.Context, conn dialect.DialectConn) error {
			return conn.Exec(hookCtx, "SET ROLE "+rlsRole)
		}))
	s.Require().NoError(scopedAdapter.RegisterReleaseHook(
		func(hookCtx context.Context, conn dialect.DialectConn) error {
			return conn.Exec(hookCtx, "RESET ROLE")
		}))
	s.Require().NoError(scoped.AddConnection(ctx,
		pool.WithConnection(string(dsn), false),
		pool.WithPreparedStatements(false),
	))

	s.adminPool = p
	s.dbPool = scoped
	p = scoped
	s.cache = cache.NewInMemoryCache()
	s.metrics = telemetry.NewMetrics()

	s.eventRepo = repository.NewEventLogRepository(p)
	s.auditRepo = repository.NewAuditEventRepository(p)
	s.defRepo = repository.NewWorkflowDefinitionRepository(p)
	s.schemaRepo = repository.NewSchemaRegistryRepository(p)
	s.instanceRepo = repository.NewWorkflowInstanceRepository(p)
	s.execRepo = repository.NewWorkflowExecutionRepository(p)
	s.outputRepo = repository.NewWorkflowOutputRepository(p)
	s.triggerRepo = repository.NewTriggerBindingRepository(p)
	s.retryRepo = repository.NewRetryPolicyRepository(p)
	s.scheduleRepo = repository.NewScheduleRepository(p)
	s.timerRepo = repository.NewWorkflowTimerRepository(p)
	s.scopeRepo = repository.NewWorkflowScopeRunRepository(p)
	s.signalWaitRepo = repository.NewWorkflowSignalWaitRepository(p)
	s.signalMsgRepo = repository.NewWorkflowSignalMessageRepository(p)
	s.signalRouteRepo = repository.NewSignalRouteRepository(p)
}

func (s *BusinessSuite) SetupTest() {
	ctx := context.Background()
	// TRUNCATE needs table ownership — run it on the superuser pool.
	s.Require().NoError(s.adminPool.DB(ctx, false).Exec(
		"TRUNCATE " + strings.Join(businessTruncateTables, ", ") + " CASCADE",
	).Error)
	s.Require().NoError(s.cache.Flush(ctx))
}

func (s *BusinessSuite) TearDownSuite() {
	ctx := context.Background()
	if s.cache != nil {
		_ = s.cache.Close()
	}
	if s.dbPool != nil {
		s.dbPool.Close(ctx)
	}
	if s.adminPool != nil {
		s.adminPool.Close(ctx)
	}
	s.FrameBaseTestSuite.TearDownSuite()
}

func (s *BusinessSuite) tenantCtx() context.Context {
	claims := &security.AuthenticationClaims{
		TenantID:    "test-tenant-001",
		PartitionID: "test-partition-001",
	}
	claims.Subject = "test-user-001"
	return claims.ClaimsToContext(context.Background())
}

func (s *BusinessSuite) schemaRegistry() SchemaRegistry {
	return NewSchemaRegistry(s.schemaRepo, s.cache)
}

func (s *BusinessSuite) workflowBusiness() WorkflowBusiness {
	return NewWorkflowBusiness(
		s.defRepo, s.scheduleRepo, s.triggerRepo, s.signalRouteRepo, s.schemaRegistry(), nil,
	)
}

func (s *BusinessSuite) stateEngine() StateEngine {
	return NewStateEngine(
		s.instanceRepo,
		s.execRepo,
		repository.NewWorkflowRuntimeRepository(s.dbPool),
		s.timerRepo,
		s.scopeRepo,
		s.signalWaitRepo,
		s.signalMsgRepo,
		s.outputRepo,
		s.auditRepo,
		s.defRepo,
		s.retryRepo,
		s.schemaRegistry(),
		s.metrics,
		s.cache,
	)
}

func (s *BusinessSuite) eventRouter() EventRouter {
	return NewEventRouter(
		s.triggerRepo,
		s.signalRouteRepo,
		s.defRepo,
		s.scheduleRepo,
		s.instanceRepo,
		s.auditRepo,
		s.stateEngine(),
		s.metrics,
		DefaultEventRouterBindingLimit,
	)
}

func (s *BusinessSuite) createWorkflow(ctx context.Context, dslBlob string) *models.WorkflowDefinition {
	def, err := s.workflowBusiness().CreateWorkflow(ctx, []byte(dslBlob))
	s.Require().NoError(err)
	return def
}

func (s *BusinessSuite) sampleDSL() string {
	return `{
  "version": "1.0",
  "name": "sample-workflow",
  "steps": [
    {
      "id": "log_step",
      "type": "call",
      "call": {
        "action": "log.entry",
        "input": {
          "level": "info",
          "message": "hello"
        }
      }
    }
  ]
}`
}
