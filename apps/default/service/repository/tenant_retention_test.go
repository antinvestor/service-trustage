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

//nolint:testpackage // package-local repository tests exercise unexported query helpers intentionally.
package repository

import (
	"context"
	"time"

	"github.com/pitabwire/frame/v2/security"

	"github.com/antinvestor/service-trustage/apps/default/service/models"
)

func (s *RepositorySuite) tenantCtxFor(tenantID string) context.Context {
	claims := &security.AuthenticationClaims{
		TenantID:    tenantID,
		PartitionID: "test-partition",
	}
	claims.Subject = "test-user"

	return claims.ClaimsToContext(context.Background())
}

// seedTerminalInstance writes a finished instance with an explicit age.
func (s *RepositorySuite) seedTerminalInstance(
	ctx context.Context,
	status models.WorkflowInstanceStatus,
	age time.Duration,
) *models.WorkflowInstance {
	s.T().Helper()

	inst := s.createInstance(ctx, "done", status)

	finishedAt := time.Now().UTC().Add(-age)
	db := s.dbPool.DB(ctx, false)
	s.Require().NoError(db.Model(&models.WorkflowInstance{}).
		Where("id = ?", inst.ID).
		UpdateColumns(map[string]any{
			"finished_at": finishedAt,
			"created_at":  finishedAt,
		}).Error)

	return inst
}

func (s *RepositorySuite) seedTimelineEntry(ctx context.Context, instanceID string, age time.Duration) string {
	s.T().Helper()

	entry := &models.WorkflowAuditEvent{
		InstanceID: instanceID,
		EventType:  "state.completed",
	}
	s.Require().NoError(s.auditRepo.Append(ctx, entry))

	db := s.dbPool.DB(ctx, false)
	s.Require().NoError(db.Model(&models.WorkflowAuditEvent{}).
		Where("id = ?", entry.ID).
		UpdateColumn("created_at", time.Now().UTC().Add(-age)).Error)

	return entry.ID
}

func (s *RepositorySuite) instanceExists(id string) bool {
	s.T().Helper()

	var count int64

	db := s.dbPool.DB(context.Background(), true)
	s.Require().NoError(db.Model(&models.WorkflowInstance{}).
		Where("id = ? AND deleted_at IS NULL", id).
		Count(&count).Error)

	return count > 0
}

func (s *RepositorySuite) timelineEntryExists(id string) bool {
	s.T().Helper()

	var count int64

	db := s.dbPool.DB(context.Background(), true)
	s.Require().NoError(db.Model(&models.WorkflowAuditEvent{}).
		Where("id = ? AND deleted_at IS NULL", id).
		Count(&count).Error)

	return count > 0
}

func (s *RepositorySuite) TestTenantRetentionRepository_UpsertAndList() {
	ctx := s.tenantCtxFor("tenant-a")

	s.Require().NoError(s.retentionRepo.Upsert(ctx, &models.TenantRetentionPolicy{
		InstanceRetentionHours: 9600,
		TimelineRetentionHours: 9600,
		Reason:                 "GFOS D-Q7: keep process runs 400 days",
	}))

	stored, err := s.retentionRepo.GetByTenant(ctx, "tenant-a")
	s.Require().NoError(err)
	s.Require().NotNil(stored)
	s.Equal(9600, stored.InstanceRetentionHours)

	// A second upsert updates in place rather than adding a second policy.
	s.Require().NoError(s.retentionRepo.Upsert(ctx, &models.TenantRetentionPolicy{
		InstanceRetentionHours: 48,
		Reason:                 "trial tenant",
	}))

	stored, err = s.retentionRepo.GetByTenant(ctx, "tenant-a")
	s.Require().NoError(err)
	s.Equal(48, stored.InstanceRetentionHours)
	s.Equal(0, stored.TimelineRetentionHours, "an unset dimension falls back to the global default")

	all, err := s.retentionRepo.ListAll(context.Background())
	s.Require().NoError(err)
	s.Len(all, 1)

	missing, err := s.retentionRepo.GetByTenant(ctx, "tenant-unknown")
	s.Require().NoError(err)
	s.Nil(missing)
}

func (s *RepositorySuite) TestTenantRetentionPolicy_FallsBackToGlobal() {
	var absent *models.TenantRetentionPolicy

	s.Equal(720, absent.InstanceRetention(720))
	s.Equal(720, absent.TimelineRetention(720))

	policy := &models.TenantRetentionPolicy{InstanceRetentionHours: 9600}
	s.Equal(9600, policy.InstanceRetention(720))
	s.Equal(720, policy.TimelineRetention(720), "unset dimension inherits the global default")
}

func (s *RepositorySuite) TestDeleteTerminalBefore_RespectsTenantScope() {
	ctxA := s.tenantCtxFor("tenant-a")
	ctxB := s.tenantCtxFor("tenant-b")

	oldA := s.seedTerminalInstance(ctxA, models.InstanceStatusCompleted, 200*time.Hour)
	oldB := s.seedTerminalInstance(ctxB, models.InstanceStatusFailed, 200*time.Hour)
	recentA := s.seedTerminalInstance(ctxA, models.InstanceStatusCompleted, time.Hour)
	runningA := s.createInstance(ctxA, "waiting", models.InstanceStatusRunning)

	// The global pass excludes tenant-a, which keeps its own retention.
	deleted, err := s.instanceRepo.DeleteTerminalBefore(context.Background(), RetentionSweep{
		Before:           time.Now().UTC().Add(-100 * time.Hour),
		Limit:            100,
		ExcludeTenantIDs: []string{"tenant-a"},
	})
	s.Require().NoError(err)
	s.Equal(int64(1), deleted)
	s.False(s.instanceExists(oldB.ID), "tenant-b is reaped by the global default")
	s.True(s.instanceExists(oldA.ID), "tenant-a is left to its own retention")

	// tenant-a's own sweep, with a longer cutoff, still keeps everything.
	deleted, err = s.instanceRepo.DeleteTerminalBefore(context.Background(), RetentionSweep{
		Before:   time.Now().UTC().Add(-9600 * time.Hour),
		Limit:    100,
		TenantID: "tenant-a",
	})
	s.Require().NoError(err)
	s.Equal(int64(0), deleted)
	s.True(s.instanceExists(oldA.ID))

	// With a shorter cutoff, tenant-a's old instance goes and the rest stay.
	deleted, err = s.instanceRepo.DeleteTerminalBefore(context.Background(), RetentionSweep{
		Before:   time.Now().UTC().Add(-100 * time.Hour),
		Limit:    100,
		TenantID: "tenant-a",
	})
	s.Require().NoError(err)
	s.Equal(int64(1), deleted)
	s.False(s.instanceExists(oldA.ID))
	s.True(s.instanceExists(recentA.ID), "an instance inside retention is kept")
	s.True(s.instanceExists(runningA.ID), "a running instance is never reaped")
}

func (s *RepositorySuite) TestDeleteTimelineBefore_RespectsTenantScope() {
	ctxA := s.tenantCtxFor("tenant-a")
	ctxB := s.tenantCtxFor("tenant-b")

	instA := s.createInstance(ctxA, "done", models.InstanceStatusCompleted)
	instB := s.createInstance(ctxB, "done", models.InstanceStatusCompleted)

	oldA := s.seedTimelineEntry(ctxA, instA.ID, 200*time.Hour)
	oldB := s.seedTimelineEntry(ctxB, instB.ID, 200*time.Hour)
	recentA := s.seedTimelineEntry(ctxA, instA.ID, time.Hour)

	deleted, err := s.auditRepo.DeleteTimelineBefore(context.Background(), RetentionSweep{
		Before:           time.Now().UTC().Add(-100 * time.Hour),
		Limit:            100,
		ExcludeTenantIDs: []string{"tenant-a"},
	})
	s.Require().NoError(err)
	s.Equal(int64(1), deleted)
	s.False(s.timelineEntryExists(oldB))
	s.True(s.timelineEntryExists(oldA))

	deleted, err = s.auditRepo.DeleteTimelineBefore(context.Background(), RetentionSweep{
		Before:   time.Now().UTC().Add(-100 * time.Hour),
		Limit:    100,
		TenantID: "tenant-a",
	})
	s.Require().NoError(err)
	s.Equal(int64(1), deleted)
	s.False(s.timelineEntryExists(oldA))
	s.True(s.timelineEntryExists(recentA))
}
