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

//nolint:testpackage // package-local tests exercise unexported business helpers intentionally.
package business

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/antinvestor/service-trustage/apps/default/service/models"
)

// lifecycleDSL is a workflow named name with one schedule "tick" on cron and
// one trigger on eventType.
func lifecycleDSL(name, cron, eventType string) []byte {
	return []byte(fmt.Sprintf(`{
		"version": "v1",
		"name": %q,
		"steps": [{"id": "s", "type": "delay", "delay": {"duration": "1s"}}],
		"triggers": [{"event_type": %q}],
		"schedules": [{"name": "tick", "cron_expr": %q}]
	}`, name, eventType, cron))
}

// lifecycleState is what a workflow name looks like across all its versions.
type lifecycleState struct {
	active          []int              // ACTIVE versions, ascending
	scheduleActive  map[int]bool       // version -> its "tick" schedule is active
	nextFire        map[int]*time.Time // version -> its "tick" next_fire_at
	bindingVersions []int              // versions with an active trigger binding
}

func (s *BusinessSuite) lifecycleState(ctx context.Context, name string) lifecycleState {
	db := s.adminPool.DB(ctx, true)
	st := lifecycleState{scheduleActive: map[int]bool{}, nextFire: map[int]*time.Time{}}
	s.Require().NoError(db.Raw(`SELECT workflow_version FROM workflow_definitions
		WHERE name = ? AND status = 'active' AND deleted_at IS NULL ORDER BY workflow_version`, name).
		Scan(&st.active).Error)
	var scheds []models.ScheduleDefinition
	s.Require().NoError(db.Where("workflow_name = ? AND name = 'tick' AND deleted_at IS NULL", name).
		Find(&scheds).Error)
	for _, sch := range scheds {
		st.scheduleActive[sch.WorkflowVersion] = sch.Active
		st.nextFire[sch.WorkflowVersion] = sch.NextFireAt
	}
	s.Require().NoError(db.Raw(`SELECT DISTINCT workflow_version FROM trigger_bindings
		WHERE workflow_name = ? AND active = true AND deleted_at IS NULL ORDER BY workflow_version`, name).
		Scan(&st.bindingVersions).Error)
	return st
}

func (s *BusinessSuite) activeSchedules(st lifecycleState) []int {
	var out []int
	for v, on := range st.scheduleActive {
		if on {
			out = append(out, v)
		}
	}
	return out
}

// createAndActivate submits dsl and activates the version it returns, the
// way the workflows loader syncs a definition.
func (s *BusinessSuite) createAndActivate(
	ctx context.Context,
	biz WorkflowBusiness,
	dsl []byte,
) *models.WorkflowDefinition {
	def, err := biz.CreateWorkflow(ctx, dsl)
	s.Require().NoError(err)
	if def.Status != models.WorkflowStatusActive {
		s.Require().NoError(biz.ActivateWorkflow(ctx, def.ID))
	}
	return def
}

// A definition change (create, then activate) leaves exactly one ACTIVE
// version: the new one owns the schedule and the trigger bindings.
func (s *BusinessSuite) TestDefinitionChange_LeavesExactlyOneActiveVersion() {
	ctx := s.tenantCtx()
	biz := s.workflowBusiness()
	const name = "w-single-active"

	for i, cron := range []string{"*/5 * * * *", "*/10 * * * *", "*/15 * * * *"} {
		def := s.createAndActivate(ctx, biz, lifecycleDSL(name, cron, "single.event"))
		s.Equal(i+1, def.WorkflowVersion)

		st := s.lifecycleState(ctx, name)
		s.Equal([]int{i + 1}, st.active, "after change %d exactly one version is ACTIVE", i+1)
		s.Equal([]int{i + 1}, s.activeSchedules(st), "only the ACTIVE version's schedule is live")
		s.NotNil(st.nextFire[i+1])
		s.Equal([]int{i + 1}, st.bindingVersions, "only the ACTIVE version's triggers are bound")
	}

	for v := 1; v <= 2; v++ {
		got, err := biz.GetWorkflow(ctx, s.versionID(ctx, name, v))
		s.Require().NoError(err)
		s.Equal(models.WorkflowStatusArchived, got.Status, "v%d is archived", v)
	}
}

func (s *BusinessSuite) versionID(ctx context.Context, name string, version int) string {
	var id string
	s.Require().NoError(s.adminPool.DB(ctx, true).Raw(
		`SELECT id FROM workflow_definitions WHERE name = ? AND workflow_version = ?`, name, version).
		Scan(&id).Error)
	return id
}

// A definition change that keeps the cron hands the pending fire over to the
// new version unchanged: no fire is skipped or added by the switch.
func (s *BusinessSuite) TestDefinitionChange_SameCronKeepsTheNextFire() {
	ctx := s.tenantCtx()
	biz := s.workflowBusiness()
	const name = "w-continuous"

	s.createAndActivate(ctx, biz, lifecycleDSL(name, "*/5 * * * *", "continuous.a"))
	before := s.lifecycleState(ctx, name).nextFire[1]
	s.Require().NotNil(before)

	s.createAndActivate(ctx, biz, lifecycleDSL(name, "*/5 * * * *", "continuous.b"))
	st := s.lifecycleState(ctx, name)
	s.Equal([]int{2}, st.active)
	s.Require().NotNil(st.nextFire[2])
	s.True(before.Equal(*st.nextFire[2]),
		"the new version fires when the old one would have: %v vs %v", before, st.nextFire[2])
	s.Nil(st.nextFire[1], "the old version can no longer fire")
}

// A fire that was due but not yet claimed when the definition changed is not
// dropped: the new version takes the due time and fires once.
func (s *BusinessSuite) TestDefinitionChange_DueFireIsNotDropped() {
	ctx := s.tenantCtx()
	biz := s.workflowBusiness()
	const name = "w-due"

	s.createAndActivate(ctx, biz, lifecycleDSL(name, "0 * * * *", "due.a"))
	due := time.Now().UTC().Add(-30 * time.Second).Truncate(time.Second)
	s.Require().NoError(s.adminPool.DB(ctx, false).Exec(
		`UPDATE schedule_definitions SET next_fire_at = ? WHERE workflow_name = ?`, due, name).Error)

	s.createAndActivate(ctx, biz, lifecycleDSL(name, "30 * * * *", "due.b"))
	st := s.lifecycleState(ctx, name)
	s.Equal([]int{2}, s.activeSchedules(st))
	s.Require().NotNil(st.nextFire[2])
	s.True(due.Equal(*st.nextFire[2]), "the due fire moves to the new version: %v vs %v", due, st.nextFire[2])
}

// Re-activating the ACTIVE version (a retried sync) keeps its next fire.
func (s *BusinessSuite) TestActivateWorkflow_ReactivationKeepsTheNextFire() {
	ctx := s.tenantCtx()
	biz := s.workflowBusiness()
	const name = "w-reactivate"

	def := s.createAndActivate(ctx, biz, lifecycleDSL(name, "*/5 * * * *", "reactivate.a"))
	due := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	s.Require().NoError(s.adminPool.DB(ctx, false).Exec(
		`UPDATE schedule_definitions SET next_fire_at = ? WHERE workflow_name = ?`, due, name).Error)

	s.Require().NoError(biz.ActivateWorkflow(ctx, def.ID))
	st := s.lifecycleState(ctx, name)
	s.Require().NotNil(st.nextFire[1])
	s.True(due.Equal(*st.nextFire[1]), "re-activation must not skip a due fire")
}

// forceActive puts version back to ACTIVE with its schedule and bindings off,
// the state older Trustage releases left behind (a superseded version that
// was never archived).
func (s *BusinessSuite) forceActive(ctx context.Context, name string, version int) {
	s.Require().NoError(s.adminPool.DB(ctx, false).Exec(
		`UPDATE workflow_definitions SET status = 'active' WHERE name = ? AND workflow_version = ?`,
		name, version).Error)
}

// Archiving one version touches only that version: the live version keeps
// its schedule and trigger bindings.
func (s *BusinessSuite) TestArchiveWorkflow_LeavesOtherVersionsRunning() {
	ctx := s.tenantCtx()
	biz := s.workflowBusiness()
	const name = "w-archive-one"

	s.createAndActivate(ctx, biz, lifecycleDSL(name, "*/5 * * * *", "archive.a"))
	s.createAndActivate(ctx, biz, lifecycleDSL(name, "*/10 * * * *", "archive.b"))
	s.forceActive(ctx, name, 1)
	liveFire := s.lifecycleState(ctx, name).nextFire[2]

	s.Require().NoError(biz.ArchiveWorkflow(ctx, s.versionID(ctx, name, 1)))
	st := s.lifecycleState(ctx, name)
	s.Equal([]int{2}, st.active)
	s.Equal([]int{2}, s.activeSchedules(st), "archiving v1 must not stop v2's schedule")
	s.Equal(liveFire, st.nextFire[2])
	s.Equal([]int{2}, st.bindingVersions, "archiving v1 must not unbind v2's triggers")
}

// A name left with two ACTIVE versions is repaired by the next sync of the
// live definition: the identical re-submit archives the stale version.
func (s *BusinessSuite) TestCreateWorkflow_IdenticalResubmitArchivesStaleActiveVersions() {
	ctx := s.tenantCtx()
	biz := s.workflowBusiness()
	const name = "w-repair"

	s.createAndActivate(ctx, biz, lifecycleDSL(name, "*/5 * * * *", "repair.a"))
	live := lifecycleDSL(name, "*/10 * * * *", "repair.b")
	s.createAndActivate(ctx, biz, live)
	s.forceActive(ctx, name, 1)
	liveFire := s.lifecycleState(ctx, name).nextFire[2]

	again, err := biz.CreateWorkflow(ctx, live)
	s.Require().NoError(err)
	s.Equal(2, again.WorkflowVersion)
	s.Equal(models.WorkflowStatusActive, again.Status)

	st := s.lifecycleState(ctx, name)
	s.Equal([]int{2}, st.active)
	s.Equal([]int{2}, s.activeSchedules(st))
	s.Equal(liveFire, st.nextFire[2], "the repair does not move the live fire")
	s.Equal([]int{2}, st.bindingVersions)
}

// Rolling back to a definition identical to an older version makes that
// definition the single ACTIVE one, with a live schedule.
func (s *BusinessSuite) TestDefinitionRollback_ToAnEarlierDefinition() {
	ctx := s.tenantCtx()
	biz := s.workflowBusiness()
	const name = "w-rollback"

	first := lifecycleDSL(name, "*/5 * * * *", "rollback.a")
	s.createAndActivate(ctx, biz, first)
	s.createAndActivate(ctx, biz, lifecycleDSL(name, "*/10 * * * *", "rollback.b"))

	back := s.createAndActivate(ctx, biz, first)
	st := s.lifecycleState(ctx, name)
	s.Equal([]int{back.WorkflowVersion}, st.active)
	s.Equal([]int{back.WorkflowVersion}, s.activeSchedules(st))
	s.Equal([]int{back.WorkflowVersion}, st.bindingVersions)
}

// Concurrent activations of different versions of one name serialise: one
// version ends up ACTIVE and it alone owns the schedule and the bindings.
func (s *BusinessSuite) TestActivateWorkflow_ConcurrentActivationsOfOneName() {
	ctx := s.tenantCtx()
	biz := s.workflowBusiness()
	const name = "w-concurrent"
	const versions = 6

	ids := make([]string, 0, versions)
	for i := range versions {
		def, err := biz.CreateWorkflow(ctx, lifecycleDSL(name, fmt.Sprintf("%d * * * *", i), "concurrent.event"))
		s.Require().NoError(err)
		ids = append(ids, def.ID)
	}

	for round := range 3 {
		var wg sync.WaitGroup
		errs := make([]error, len(ids))
		start := make(chan struct{})
		for i, id := range ids {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				errs[i] = biz.ActivateWorkflow(ctx, id)
			}()
		}
		close(start)
		wg.Wait()

		st := s.lifecycleState(ctx, name)
		s.Len(st.active, 1, "round %d: exactly one ACTIVE version", round)
		if len(st.active) != 1 {
			return
		}
		winner := st.active[0]
		s.Equal([]int{winner}, s.activeSchedules(st), "round %d: only the winner's schedule is live", round)
		s.Equal([]int{winner}, st.bindingVersions, "round %d: only the winner's triggers are bound", round)
		for i, err := range errs {
			if err != nil {
				s.Require().ErrorIs(err, ErrInvalidWorkflowStatus,
					"round %d: activation %d may only lose to an archive", round, i)
			}
		}

		// Next round: fresh drafts so every activation competes again.
		ids = ids[:0]
		for i := range versions {
			cron := fmt.Sprintf("%d %d * * *", i, round+1)
			def, err := biz.CreateWorkflow(ctx, lifecycleDSL(name, cron, "concurrent.event"))
			s.Require().NoError(err)
			ids = append(ids, def.ID)
		}
	}
}

// A fire that was due when the definition changed is fired exactly once by
// the scheduler: on the new version, not also on the superseded one.
func (s *BusinessSuite) TestDefinitionChange_DueFireFiresExactlyOnce() {
	ctx := s.tenantCtx()
	biz := s.workflowBusiness()
	const name = "w-fire-once"

	s.createAndActivate(ctx, biz, lifecycleDSL(name, "0 * * * *", "fire.a"))
	due := time.Now().UTC().Add(-10 * time.Second)
	s.Require().NoError(s.adminPool.DB(ctx, false).Exec(
		`UPDATE schedule_definitions SET next_fire_at = ? WHERE workflow_name = ?`, due, name).Error)
	s.createAndActivate(ctx, biz, lifecycleDSL(name, "30 * * * *", "fire.b"))

	firedVersions := map[int]int{}
	plan := func(_ context.Context, sched *models.ScheduleDefinition) (*models.EventLog, *time.Time, int, error) {
		if sched.WorkflowName == name {
			firedVersions[sched.WorkflowVersion]++
		}
		next := time.Now().UTC().Add(time.Hour)
		return nil, &next, 0, nil
	}
	for range 3 {
		_, _, err := s.scheduleRepo.ClaimAndFireBatch(ctx, plan, time.Now().UTC(), 100)
		s.Require().NoError(err)
	}
	s.Equal(map[int]int{2: 1}, firedVersions, "the due fire runs once, on the new version")
}
