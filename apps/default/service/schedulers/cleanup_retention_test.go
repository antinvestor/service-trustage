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

//nolint:testpackage // package-local scheduler tests exercise unexported sweep helpers intentionally.
package schedulers

import (
	"context"
	"time"

	"github.com/pitabwire/frame/v2/security"

	"github.com/antinvestor/service-trustage/apps/default/config"
	"github.com/antinvestor/service-trustage/apps/default/service/models"
)

func (s *SchedulerSuite) retentionTenantCtx(tenantID string) context.Context {
	claims := &security.AuthenticationClaims{
		TenantID:    tenantID,
		PartitionID: "test-partition",
	}
	claims.Subject = "test-user"

	return claims.ClaimsToContext(context.Background())
}

func (s *SchedulerSuite) seedFinishedInstance(ctx context.Context, age time.Duration) *models.WorkflowInstance {
	s.T().Helper()

	inst := &models.WorkflowInstance{
		WorkflowName:    "proposal_lifecycle",
		WorkflowVersion: 1,
		CurrentState:    "executed",
		Status:          models.InstanceStatusCompleted,
		Revision:        1,
	}
	s.Require().NoError(s.instanceRepo.Create(ctx, inst))

	at := time.Now().UTC().Add(-age)
	s.Require().NoError(s.dbPool.DB(ctx, false).Model(&models.WorkflowInstance{}).
		Where("id = ?", inst.ID).
		UpdateColumns(map[string]any{"finished_at": at, "created_at": at}).Error)

	return inst
}

func (s *SchedulerSuite) seedTimeline(ctx context.Context, instanceID string, age time.Duration) string {
	s.T().Helper()

	entry := &models.WorkflowAuditEvent{InstanceID: instanceID, EventType: "state.completed"}
	s.Require().NoError(s.auditRepo.Append(ctx, entry))

	s.Require().NoError(s.dbPool.DB(ctx, false).Model(&models.WorkflowAuditEvent{}).
		Where("id = ?", entry.ID).
		UpdateColumn("created_at", time.Now().UTC().Add(-age)).Error)

	return entry.ID
}

func (s *SchedulerSuite) rowExists(model any, id string) bool {
	s.T().Helper()

	var count int64

	s.Require().NoError(s.dbPool.DB(context.Background(), true).Model(model).
		Where("id = ? AND deleted_at IS NULL", id).
		Count(&count).Error)

	return count > 0
}

// TestCleanupScheduler_TenantRetentionOverridesGlobalDefault covers the reaper
// honouring a per-tenant override in both directions: a tenant that keeps data
// longer than the deployment default is not reaped by the global pass, and a
// tenant that keeps it for less is reaped sooner.
func (s *SchedulerSuite) TestCleanupScheduler_TenantRetentionOverridesGlobalDefault() {
	longCtx := s.retentionTenantCtx("tenant-long")
	shortCtx := s.retentionTenantCtx("tenant-short")
	defaultCtx := s.retentionTenantCtx("tenant-default")

	// Global default: 10 days of timeline, 10 days of instances.
	cfg := &config.Config{
		RetentionDays:          10,
		InstanceRetentionHours: 240,
	}

	// tenant-long keeps process runs for 400 days (GFOS D-Q7).
	s.Require().NoError(s.retentionRepo.Upsert(longCtx, &models.TenantRetentionPolicy{
		InstanceRetentionHours: 9600,
		TimelineRetentionHours: 9600,
		Reason:                 "GFOS D-Q7",
	}))

	// tenant-short keeps only a day.
	s.Require().NoError(s.retentionRepo.Upsert(shortCtx, &models.TenantRetentionPolicy{
		InstanceRetentionHours: 24,
		TimelineRetentionHours: 24,
	}))

	const age = 100 * 24 * time.Hour // older than the global default, younger than 400 days

	longInstance := s.seedFinishedInstance(longCtx, age)
	shortInstance := s.seedFinishedInstance(shortCtx, age)
	defaultInstance := s.seedFinishedInstance(defaultCtx, age)
	freshDefaultInstance := s.seedFinishedInstance(defaultCtx, time.Hour)

	longEntry := s.seedTimeline(longCtx, longInstance.ID, age)
	shortEntry := s.seedTimeline(shortCtx, shortInstance.ID, age)
	defaultEntry := s.seedTimeline(defaultCtx, defaultInstance.ID, age)
	freshEntry := s.seedTimeline(defaultCtx, freshDefaultInstance.ID, time.Hour)

	scheduler := NewCleanupScheduler(s.eventRepo, s.auditRepo, cfg,
		WithTenantRetention(s.instanceRepo, s.retentionRepo),
	)

	deleted := scheduler.RunOnce(context.Background())
	s.Positive(deleted)

	s.True(s.rowExists(&models.WorkflowInstance{}, longInstance.ID),
		"a tenant retaining runs for 400 days must survive the global default sweep")
	s.True(s.rowExists(&models.WorkflowAuditEvent{}, longEntry),
		"timeline entries follow the same override")

	s.False(s.rowExists(&models.WorkflowInstance{}, shortInstance.ID))
	s.False(s.rowExists(&models.WorkflowAuditEvent{}, shortEntry))

	s.False(s.rowExists(&models.WorkflowInstance{}, defaultInstance.ID))
	s.False(s.rowExists(&models.WorkflowAuditEvent{}, defaultEntry))

	s.True(s.rowExists(&models.WorkflowInstance{}, freshDefaultInstance.ID))
	s.True(s.rowExists(&models.WorkflowAuditEvent{}, freshEntry))
}

// TestCleanupScheduler_InstanceRetentionIsOptIn: with no global instance
// retention and no override, terminal instances are kept.
func (s *SchedulerSuite) TestCleanupScheduler_InstanceRetentionIsOptIn() {
	ctx := s.retentionTenantCtx("tenant-default")

	old := s.seedFinishedInstance(ctx, 500*24*time.Hour)

	cfg := &config.Config{RetentionDays: 1, InstanceRetentionHours: 0}

	scheduler := NewCleanupScheduler(s.eventRepo, s.auditRepo, cfg,
		WithTenantRetention(s.instanceRepo, s.retentionRepo),
	)
	scheduler.RunOnce(context.Background())

	s.True(s.rowExists(&models.WorkflowInstance{}, old.ID),
		"instances are only reaped when a retention is configured")
}
