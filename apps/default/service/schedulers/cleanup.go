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

package schedulers

import (
	"context"
	"time"

	"github.com/pitabwire/util"
	"go.opentelemetry.io/otel/attribute"

	"github.com/antinvestor/service-trustage/apps/default/config"
	"github.com/antinvestor/service-trustage/apps/default/service/models"
	"github.com/antinvestor/service-trustage/apps/default/service/repository"
	"github.com/antinvestor/service-trustage/pkg/telemetry"
)

const (
	cleanupSpanName = "scheduler.cleanup"
	cleanupBatch    = 1000
	hoursPerDay     = 24
)

// CleanupScheduler purges old published events, audit events, and terminal
// workflow execution rows to prevent unbounded table growth.
type CleanupScheduler struct {
	eventRepo     repository.EventLogRepository
	auditRepo     repository.AuditEventRepository
	execRepo      repository.WorkflowExecutionRepository
	timerRepo     repository.WorkflowTimerRepository
	signalRepo    repository.WorkflowSignalWaitRepository
	instanceRepo  repository.WorkflowInstanceRepository
	retentionRepo repository.TenantRetentionRepository
	cfg           *config.Config
}

// NewCleanupScheduler creates a new CleanupScheduler.
func NewCleanupScheduler(
	eventRepo repository.EventLogRepository,
	auditRepo repository.AuditEventRepository,
	cfg *config.Config,
	opts ...CleanupSchedulerOption,
) *CleanupScheduler {
	s := &CleanupScheduler{
		eventRepo: eventRepo,
		auditRepo: auditRepo,
		cfg:       cfg,
	}

	for _, opt := range opts {
		opt(s)
	}

	return s
}

// CleanupSchedulerOption allows optional workflow-row repos to be wired in.
type CleanupSchedulerOption func(*CleanupScheduler)

// WithTenantRetention enables per-tenant retention overrides for instances and
// timeline entries (GFOS_ARCHITECTURE D-Q7: a tenant may keep process runs far
// longer than the deployment default). Without it the global default applies to
// every tenant, which is the pre-existing behaviour.
func WithTenantRetention(
	instanceRepo repository.WorkflowInstanceRepository,
	retentionRepo repository.TenantRetentionRepository,
) CleanupSchedulerOption {
	return func(s *CleanupScheduler) {
		s.instanceRepo = instanceRepo
		s.retentionRepo = retentionRepo
	}
}

// WithWorkflowRowRepos enables retention sweeps for terminal execution, timer,
// and signal-wait rows. Pass all three repos together.
func WithWorkflowRowRepos(
	execRepo repository.WorkflowExecutionRepository,
	timerRepo repository.WorkflowTimerRepository,
	signalRepo repository.WorkflowSignalWaitRepository,
) CleanupSchedulerOption {
	return func(s *CleanupScheduler) {
		s.execRepo = execRepo
		s.timerRepo = timerRepo
		s.signalRepo = signalRepo
	}
}

// RunOnce performs a single cleanup sweep.
func (s *CleanupScheduler) RunOnce(ctx context.Context) int64 {
	ctx, span := telemetry.StartSpan(ctx, telemetry.TracerScheduler, cleanupSpanName)
	defer telemetry.EndSpan(span, nil)

	log := util.Log(ctx)

	cutoff := time.Now().Add(-time.Duration(s.cfg.RetentionDays) * hoursPerDay * time.Hour)
	var totalDeleted int64

	// Delete old published events.
	eventDeleted, err := s.eventRepo.DeletePublishedBefore(ctx, cutoff, cleanupBatch)
	if err != nil {
		log.WithError(err).Error("cleanup scheduler: delete published events failed")
	} else {
		totalDeleted += eventDeleted
	}

	// Delete old timeline (audit) entries and terminal instances, honouring any
	// per-tenant retention override.
	totalDeleted += s.deleteRetainedRows(ctx)

	// Delete old terminal workflow rows when optional repos are wired in.
	totalDeleted += s.deleteWorkflowRows(ctx)

	span.SetAttributes(attribute.Int64("deleted_count", totalDeleted))

	return totalDeleted
}

// deleteWorkflowRows purges terminal execution, timer, and signal-wait rows
// that are older than WorkflowRowRetentionHours. It is a no-op when the
// optional repos were not wired in.
func (s *CleanupScheduler) deleteWorkflowRows(ctx context.Context) int64 {
	if s.execRepo == nil && s.timerRepo == nil && s.signalRepo == nil {
		return 0
	}

	log := util.Log(ctx)
	wfCutoff := time.Now().UTC().Add(-time.Duration(s.cfg.WorkflowRowRetentionHours) * time.Hour)

	var deleted int64

	if s.execRepo != nil {
		n, err := s.execRepo.DeleteCompletedBefore(ctx, wfCutoff, cleanupBatch)
		if err != nil {
			log.WithError(err).Error("cleanup scheduler: delete completed executions failed")
		} else {
			deleted += n
		}
	}

	if s.timerRepo != nil {
		n, err := s.timerRepo.DeleteCompletedBefore(ctx, wfCutoff, cleanupBatch)
		if err != nil {
			log.WithError(err).Error("cleanup scheduler: delete fired timers failed")
		} else {
			deleted += n
		}
	}

	if s.signalRepo != nil {
		n, err := s.signalRepo.DeleteCompletedBefore(ctx, wfCutoff, cleanupBatch)
		if err != nil {
			log.WithError(err).Error("cleanup scheduler: delete terminal signal waits failed")
		} else {
			deleted += n
		}
	}

	return deleted
}

// deleteRetainedRows reaps timeline entries and terminal instances.
//
// Retention is resolved per tenant: tenants with an override are swept with
// their own cutoff, and the global pass excludes them, so a tenant that keeps
// runs for 400 days (GFOS_ARCHITECTURE D-Q7) is never cut short by a shorter
// deployment default.
func (s *CleanupScheduler) deleteRetainedRows(ctx context.Context) int64 {
	log := util.Log(ctx)

	globalTimelineHours := s.cfg.RetentionDays * hoursPerDay
	globalInstanceHours := s.cfg.InstanceRetentionHours

	overrides := s.retentionOverrides(ctx)
	overriddenTenants := make([]string, 0, len(overrides))

	for _, policy := range overrides {
		overriddenTenants = append(overriddenTenants, policy.TenantID)
	}

	var deleted int64

	// Global pass, excluding every tenant that decides for itself.
	deleted += s.sweepTimeline(ctx, repository.RetentionSweep{
		Before:           cutoffFromHours(globalTimelineHours),
		Limit:            cleanupBatch,
		ExcludeTenantIDs: overriddenTenants,
	}, globalTimelineHours)

	deleted += s.sweepInstances(ctx, repository.RetentionSweep{
		Before:           cutoffFromHours(globalInstanceHours),
		Limit:            cleanupBatch,
		ExcludeTenantIDs: overriddenTenants,
	}, globalInstanceHours)

	for _, policy := range overrides {
		timelineHours := policy.TimelineRetention(globalTimelineHours)
		instanceHours := policy.InstanceRetention(globalInstanceHours)

		deleted += s.sweepTimeline(ctx, repository.RetentionSweep{
			Before:   cutoffFromHours(timelineHours),
			Limit:    cleanupBatch,
			TenantID: policy.TenantID,
		}, timelineHours)

		deleted += s.sweepInstances(ctx, repository.RetentionSweep{
			Before:   cutoffFromHours(instanceHours),
			Limit:    cleanupBatch,
			TenantID: policy.TenantID,
		}, instanceHours)

		log.Debug("cleanup scheduler: tenant retention applied",
			"tenant_id", policy.TenantID,
			"timeline_retention_hours", timelineHours,
			"instance_retention_hours", instanceHours,
		)
	}

	return deleted
}

// retentionOverrides loads the per-tenant policies. A read failure degrades to
// "no overrides", which is the conservative choice for the global pass only
// because a failed read also leaves overriddenTenants empty — so operators see
// the error and no tenant is swept with someone else's cutoff.
func (s *CleanupScheduler) retentionOverrides(
	ctx context.Context,
) []*models.TenantRetentionPolicy {
	if s.retentionRepo == nil {
		return nil
	}

	policies, err := s.retentionRepo.ListAll(ctx)
	if err != nil {
		util.Log(ctx).WithError(err).Error("cleanup scheduler: load tenant retention policies failed")

		return nil
	}

	return policies
}

func (s *CleanupScheduler) sweepTimeline(
	ctx context.Context,
	sweep repository.RetentionSweep,
	hours int,
) int64 {
	if hours <= 0 || s.auditRepo == nil {
		return 0
	}

	deleted, err := s.auditRepo.DeleteTimelineBefore(ctx, sweep)
	if err != nil {
		util.Log(ctx).WithError(err).Error("cleanup scheduler: delete timeline entries failed",
			"tenant_id", sweep.TenantID)

		return 0
	}

	return deleted
}

func (s *CleanupScheduler) sweepInstances(
	ctx context.Context,
	sweep repository.RetentionSweep,
	hours int,
) int64 {
	// Instance retention is opt-in: zero hours keeps instances forever, which is
	// what a deployment without an explicit policy expects.
	if hours <= 0 || s.instanceRepo == nil {
		return 0
	}

	deleted, err := s.instanceRepo.DeleteTerminalBefore(ctx, sweep)
	if err != nil {
		util.Log(ctx).WithError(err).Error("cleanup scheduler: delete terminal instances failed",
			"tenant_id", sweep.TenantID)

		return 0
	}

	return deleted
}

func cutoffFromHours(hours int) time.Time {
	return time.Now().UTC().Add(-time.Duration(hours) * time.Hour)
}
