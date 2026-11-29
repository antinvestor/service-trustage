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

package business

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/pitabwire/util"
	"gorm.io/gorm"

	"github.com/antinvestor/service-trustage/apps/default/service/models"
	"github.com/antinvestor/service-trustage/apps/default/service/repository"
	"github.com/antinvestor/service-trustage/dsl"
	"github.com/antinvestor/service-trustage/pkg/telemetry"
)

// WorkflowBusiness manages workflow definition lifecycle.
type WorkflowBusiness interface {
	CreateWorkflow(
		ctx context.Context,
		dslBlob json.RawMessage,
	) (*models.WorkflowDefinition, error)
	GetWorkflow(ctx context.Context, id string) (*models.WorkflowDefinition, error)
	GetWorkflowWithSchedules(
		ctx context.Context, id string,
	) (*models.WorkflowDefinition, []*models.ScheduleDefinition, error)
	ListWorkflows(ctx context.Context, name string, limit int) ([]*models.WorkflowDefinition, error)
	SearchWorkflows(ctx context.Context, filter WorkflowListFilter) (*WorkflowListPage, error)
	ActivateWorkflow(ctx context.Context, id string) error
	ArchiveWorkflow(ctx context.Context, id string) error
}

type WorkflowListFilter struct {
	Name    string
	Query   string
	IDQuery string
	Cursor  string
	Limit   int
}

type WorkflowListPage struct {
	Items      []*models.WorkflowDefinition
	NextCursor string
}

type workflowBusiness struct {
	defRepo      repository.WorkflowDefinitionRepository
	scheduleRepo repository.ScheduleRepository
	triggerRepo  repository.TriggerBindingRepository
	routeRepo    repository.SignalRouteRepository
	schemaReg    SchemaRegistry
	metrics      *telemetry.Metrics
}

// NewWorkflowBusiness creates a new WorkflowBusiness.
func NewWorkflowBusiness(
	defRepo repository.WorkflowDefinitionRepository,
	scheduleRepo repository.ScheduleRepository,
	triggerRepo repository.TriggerBindingRepository,
	routeRepo repository.SignalRouteRepository,
	schemaReg SchemaRegistry,
	metrics *telemetry.Metrics,
) WorkflowBusiness {
	return &workflowBusiness{
		defRepo:      defRepo,
		scheduleRepo: scheduleRepo,
		triggerRepo:  triggerRepo,
		routeRepo:    routeRepo,
		schemaReg:    schemaReg,
		metrics:      metrics,
	}
}

// CreateWorkflow parses and validates a DSL document, registers schemas, and persists the definition.
func (b *workflowBusiness) CreateWorkflow(
	ctx context.Context,
	dslBlob json.RawMessage,
) (*models.WorkflowDefinition, error) {
	def, err := b.createWorkflow(ctx, dslBlob)
	b.metrics.RecordWorkflowLifecycle(ctx, "create", err == nil)
	return def, err
}

func (b *workflowBusiness) createWorkflow(
	ctx context.Context,
	dslBlob json.RawMessage,
) (*models.WorkflowDefinition, error) {
	log := util.Log(ctx)

	spec, err := dsl.Parse(dslBlob)
	if err != nil {
		return nil, fmt.Errorf("parse DSL: %w", err)
	}
	if res := dsl.Validate(spec); !res.Valid() {
		return nil, fmt.Errorf("%w: %w", ErrDSLValidationFailed, res.Error())
	}
	err = validateExecutableWorkflow(spec)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrDSLValidationFailed, err)
	}

	// Version-bump on change. Trustage has no UpdateWorkflow, so callers change a
	// workflow's cron/DSL by archiving the old one and creating a new one with the
	// SAME name. Reusing version 1 then collides with the archived row on the
	// partial unique indexes (idx_wd_name_version / idx_sd_workflow_unique /
	// idx_wss_unique), which left every per-source crawl schedule stuck DRAFT.
	// Instead create the NEXT version: max(existing)+1. Short-circuit to the
	// existing row when an identical, non-archived version is already present so
	// a re-submit stays idempotent (no version churn).
	existing, err := b.defRepo.ListByNameForUpdate(ctx, spec.Name)
	if err != nil {
		return nil, fmt.Errorf("list existing versions: %w", err)
	}
	version, identical := nextVersionOrIdentical(existing, dslBlob)
	if identical != nil {
		// Identical live version already exists — idempotent. An ACTIVE one
		// is re-activated: that re-asserts its routing and schedules (keeping
		// their pending fires) and archives any other version of the name
		// still ACTIVE, so the next sync repairs a name older releases left
		// with several ACTIVE versions.
		if identical.Status == models.WorkflowStatusActive {
			if actErr := b.activateWorkflow(ctx, identical.ID); actErr != nil {
				return nil, actErr
			}
		}
		return identical, nil
	}

	def := &models.WorkflowDefinition{
		Name:            spec.Name,
		WorkflowVersion: version,
		Status:          models.WorkflowStatusDraft,
		DSLBlob:         string(dslBlob),
	}
	if spec.Timeout.Duration > 0 {
		def.TimeoutSeconds = int64(spec.Timeout.Duration.Seconds())
	}

	err = b.registerStepSchemas(ctx, spec, version)
	if err != nil {
		return nil, fmt.Errorf("register schemas: %w", err)
	}

	// Tx1: workflow row (single-table auto-commit).
	err = b.defRepo.Create(ctx, def)
	if err != nil {
		return nil, fmt.Errorf("persist workflow: %w", err)
	}

	// Tx2: schedule rows (single-table atomic batch). If this fails, the
	// workflow is an orphan DRAFT — harmless because DRAFT doesn't fire;
	// retry is blocked by idx_wd_name_version on the workflow.
	scheds, err := planScheduleRows(def, spec)
	if err != nil {
		return nil, err
	}
	if len(scheds) > 0 {
		err = b.scheduleRepo.CreateBatch(ctx, scheds)
		if err != nil {
			log.WithError(err).Error("schedule materialisation failed; workflow is orphan DRAFT",
				"workflow_id", def.ID, "name", def.Name)
			return nil, fmt.Errorf(
				"materialise schedules (orphan DRAFT at workflow %s; retry blocked by idx_wd_name_version): %w",
				def.ID,
				err,
			)
		}
	}

	log.Info("workflow created", "workflow_id", def.ID, "name", def.Name)
	return def, nil
}

// nextVersionOrIdentical returns the version a new definition would take
// (max existing + 1) and, when one exists, the non-archived version whose DSL
// is identical to dslBlob.
func nextVersionOrIdentical(
	existing []*models.WorkflowDefinition,
	dslBlob json.RawMessage,
) (int, *models.WorkflowDefinition) {
	version := 1
	for _, e := range existing {
		if e.WorkflowVersion >= version {
			version = e.WorkflowVersion + 1
		}
		if e.Status != models.WorkflowStatusArchived && sameDSL(e.DSLBlob, dslBlob) {
			return version, e
		}
	}
	return version, nil
}

// sameDSL reports whether two DSL documents are semantically identical,
// ignoring whitespace and object-key ordering. dsl_blob is stored as jsonb,
// which normalises the text, so a byte compare against the raw input never
// matches — this is what the version-bump idempotency check uses to recognise
// an unchanged re-submit.
func sameDSL(stored string, incoming json.RawMessage) bool {
	var a, b any
	if json.Unmarshal([]byte(stored), &a) != nil {
		return false
	}
	if json.Unmarshal(incoming, &b) != nil {
		return false
	}
	return reflect.DeepEqual(a, b)
}

// planScheduleRows builds []*ScheduleDefinition from spec.Schedules for
// CreateBatch. Pure — no DB access.
func planScheduleRows(
	def *models.WorkflowDefinition,
	spec *dsl.WorkflowSpec,
) ([]*models.ScheduleDefinition, error) {
	out := make([]*models.ScheduleDefinition, 0, len(spec.Schedules))
	for _, sspec := range spec.Schedules {
		payloadJSON := "{}"
		if len(sspec.InputPayload) > 0 {
			raw, err := json.Marshal(sspec.InputPayload)
			if err != nil {
				return nil, fmt.Errorf("marshal input_payload for %s: %w", sspec.Name, err)
			}
			payloadJSON = string(raw)
		}

		tz := sspec.Timezone
		if tz == "" {
			tz = "UTC"
		}

		sched := &models.ScheduleDefinition{
			Name:            sspec.Name,
			CronExpr:        sspec.CronExpr,
			Timezone:        tz,
			WorkflowName:    def.Name,
			WorkflowVersion: def.WorkflowVersion,
			InputPayload:    payloadJSON,
			Active:          false,
			NextFireAt:      nil,
			JitterSeconds:   0,
		}
		sched.CopyPartitionInfo(&def.BaseModel)
		out = append(out, sched)
	}
	return out, nil
}

func validateExecutableWorkflow(spec *dsl.WorkflowSpec) error {
	for _, step := range dsl.CollectAllSteps(spec) {
		switch step.Type {
		case dsl.StepTypeCall,
			dsl.StepTypeSequence,
			dsl.StepTypeIf,
			dsl.StepTypeDelay,
			dsl.StepTypeParallel,
			dsl.StepTypeForeach,
			dsl.StepTypeSignalWait,
			dsl.StepTypeSignalSend:
			continue
		default:
			return fmt.Errorf(
				"step %q uses unsupported runtime step type %q",
				step.ID,
				step.Type,
			)
		}
	}

	return nil
}

// registerStepSchemas iterates all steps in the DSL and registers input/output schemas
// for call steps that define them via their adapter schemas.
func (b *workflowBusiness) registerStepSchemas(
	ctx context.Context,
	spec *dsl.WorkflowSpec,
	version int,
) error {
	for _, step := range dsl.CollectAllSteps(spec) {
		inputSchema, outputSchema, errorSchema, ok := defaultSchemasForStep(step)
		if !ok {
			continue
		}

		if _, err := b.schemaReg.RegisterSchema(
			ctx, spec.Name, version, step.ID,
			models.SchemaTypeInput, inputSchema,
		); err != nil {
			return fmt.Errorf("register input schema for step %s: %w", step.ID, err)
		}

		if _, err := b.schemaReg.RegisterSchema(
			ctx, spec.Name, version, step.ID,
			models.SchemaTypeOutput, outputSchema,
		); err != nil {
			return fmt.Errorf("register output schema for step %s: %w", step.ID, err)
		}

		if _, err := b.schemaReg.RegisterSchema(
			ctx, spec.Name, version, step.ID,
			models.SchemaTypeError, errorSchema,
		); err != nil {
			return fmt.Errorf("register error schema for step %s: %w", step.ID, err)
		}
	}

	return nil
}

func defaultSchemasForStep(
	step *dsl.StepSpec,
) (json.RawMessage, json.RawMessage, json.RawMessage, bool) {
	objectSchema := json.RawMessage(`{"type":"object"}`)
	errorSchema := json.RawMessage(`{
		"type": "object",
		"properties": {
			"class": {"type": "string"},
			"code": {"type": "string"},
			"message": {"type": "string"}
		},
		"required": ["class", "code", "message"]
	}`)

	switch step.Type {
	case dsl.StepTypeCall, dsl.StepTypeDelay, dsl.StepTypeSequence, dsl.StepTypeSignalSend:
		return objectSchema, objectSchema, errorSchema, true
	case dsl.StepTypeParallel:
		return objectSchema, json.RawMessage(`{
			"type":"object",
			"properties":{
				"branches":{"type":"array"}
			},
			"required":["branches"]
		}`), errorSchema, true
	case dsl.StepTypeForeach:
		return objectSchema, json.RawMessage(`{
			"type":"object",
			"properties":{
				"items":{"type":"array"}
			},
			"required":["items"]
		}`), errorSchema, true
	case dsl.StepTypeSignalWait:
		return objectSchema, objectSchema, errorSchema, true
	case dsl.StepTypeIf:
		return objectSchema, json.RawMessage(`{
			"type":"object",
			"properties":{
				"branch":{"type":"string","enum":["then","else"]}
			},
			"required":["branch"]
		}`), errorSchema, true
	default:
		return nil, nil, nil, false
	}
}

func (b *workflowBusiness) GetWorkflow(
	ctx context.Context,
	id string,
) (*models.WorkflowDefinition, error) {
	def, err := b.defRepo.GetByID(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrWorkflowNotFound, err)
	}

	return def, nil
}

func (b *workflowBusiness) GetWorkflowWithSchedules(
	ctx context.Context,
	id string,
) (*models.WorkflowDefinition, []*models.ScheduleDefinition, error) {
	def, err := b.defRepo.GetByID(ctx, id)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", ErrWorkflowNotFound, err)
	}

	scheds, err := b.scheduleRepo.ListByWorkflow(ctx, def.Name, def.WorkflowVersion)
	if err != nil {
		return nil, nil, fmt.Errorf("list schedules: %w", err)
	}

	return def, scheds, nil
}

func (b *workflowBusiness) ListWorkflows(
	ctx context.Context,
	name string,
	limit int,
) ([]*models.WorkflowDefinition, error) {
	return b.defRepo.ListActiveByName(ctx, name, limit)
}

func (b *workflowBusiness) SearchWorkflows(
	ctx context.Context,
	filter WorkflowListFilter,
) (*WorkflowListPage, error) {
	page, err := b.defRepo.ListPage(ctx, repository.WorkflowDefinitionListFilter{
		Name:    filter.Name,
		Query:   filter.Query,
		IDQuery: filter.IDQuery,
		Cursor:  filter.Cursor,
		Limit:   filter.Limit,
	})
	if err != nil {
		return nil, err
	}

	return &WorkflowListPage{
		Items:      page.Items,
		NextCursor: page.NextCursor,
	}, nil
}

func (b *workflowBusiness) ActivateWorkflow(ctx context.Context, id string) error {
	err := b.activateWorkflow(ctx, id)
	b.metrics.RecordWorkflowLifecycle(ctx, "activate", err == nil)
	return err
}

func (b *workflowBusiness) activateWorkflow(ctx context.Context, id string) error {
	// One transaction: lock every version of the name, archive the other
	// ACTIVE versions, hand the schedules and trigger bindings to this one.
	// A failure leaves the previous state intact; a retry re-runs it.
	def, err := b.defRepo.ActivateVersion(ctx, id, planActivation)
	if err != nil {
		return classifyLifecycleErr(err)
	}
	util.Log(ctx).Info("workflow activated", "workflow_id", def.ID, "name", def.Name,
		"version", def.WorkflowVersion)
	return nil
}

func classifyLifecycleErr(err error) error {
	switch {
	case errors.Is(err, repository.ErrDefinitionTransition):
		return fmt.Errorf("%w: %w", ErrInvalidWorkflowStatus, err)
	case errors.Is(err, gorm.ErrRecordNotFound):
		return fmt.Errorf("%w: %w", ErrWorkflowNotFound, err)
	default:
		return err
	}
}

// planActivation is the ActivationPlanner of ActivateWorkflow. It runs inside
// the activation transaction, on locked rows.
//
// Each of the version's schedules gets its next fire so that switching
// versions neither skips nor repeats a fire:
//   - a schedule that is already active keeps its next fire (re-activation);
//   - otherwise, when another version's active schedule of the same name is
//     taken over, its pending fire carries over if the cron and time zone are
//     unchanged, and a fire that is already due carries over whatever the
//     cron (it fires once, on the new version);
//   - otherwise the next fire is computed from now.
//
// The superseded schedule is turned off in the same transaction, so the
// scheduler fires a carried-over time once.
func planActivation(
	def *models.WorkflowDefinition,
	own, othersActive []*models.ScheduleDefinition,
	now time.Time,
) (*repository.ActivationPlan, error) {
	spec, err := dsl.Parse([]byte(def.DSLBlob))
	if err != nil {
		return nil, fmt.Errorf("parse DSL: %w", err)
	}
	bindings, routes := planRouting(spec)

	previous := make(map[string]*models.ScheduleDefinition, len(othersActive))
	for _, sch := range othersActive {
		if sch.NextFireAt == nil {
			continue
		}
		if cur, ok := previous[sch.Name]; !ok || sch.NextFireAt.Before(*cur.NextFireAt) {
			previous[sch.Name] = sch
		}
	}

	fires := make([]repository.ScheduleActivation, 0, len(own))
	for _, sch := range own {
		if sch.Active && sch.NextFireAt != nil {
			fires = append(fires, repository.ScheduleActivation{
				ID: sch.ID, NextFireAt: *sch.NextFireAt, JitterSeconds: sch.JitterSeconds,
			})
			continue
		}
		if prev, ok := previous[sch.Name]; ok {
			sameCadence := prev.CronExpr == sch.CronExpr && prev.Timezone == sch.Timezone
			if sameCadence || !prev.NextFireAt.After(now) {
				fires = append(fires, repository.ScheduleActivation{
					ID: sch.ID, NextFireAt: *prev.NextFireAt, JitterSeconds: prev.JitterSeconds,
				})
				continue
			}
		}
		fire, planErr := nextScheduleFire(sch, now)
		if planErr != nil {
			return nil, planErr
		}
		fires = append(fires, fire)
	}

	return &repository.ActivationPlan{Fires: fires, Bindings: bindings, Routes: routes}, nil
}

// nextScheduleFire is the schedule's next nominal fire after now plus its
// deterministic jitter.
func nextScheduleFire(sch *models.ScheduleDefinition, now time.Time) (repository.ScheduleActivation, error) {
	cronSched, err := dsl.ParseCron(sch.CronExpr)
	if err != nil {
		return repository.ScheduleActivation{}, fmt.Errorf("parse cron for %s: %w", sch.Name, err)
	}
	nominal, err := cronSched.NextInZone(now, sch.Timezone)
	if err != nil {
		return repository.ScheduleActivation{}, fmt.Errorf("timezone for %s: %w", sch.Name, err)
	}
	jitter := dsl.JitterFor(sch.ID, cronSched, nominal)
	return repository.ScheduleActivation{
		ID:            sch.ID,
		NextFireAt:    nominal.Add(jitter),
		JitterSeconds: int(jitter / time.Second),
	}, nil
}

// planRouting builds the binding and route rows for spec. Pure — no DB access.
func planRouting(spec *dsl.WorkflowSpec) ([]*models.TriggerBinding, []*models.SignalRoute) {
	bindings := make([]*models.TriggerBinding, 0, len(spec.Triggers))
	for _, t := range spec.Triggers {
		if t == nil {
			continue
		}
		bindings = append(bindings, &models.TriggerBinding{
			EventType:    t.EventType,
			EventFilter:  t.Filter,
			KeyExpr:      t.Key,
			InputMapping: "{}",
			Active:       true,
		})
	}

	routes := make([]*models.SignalRoute, 0, len(spec.Signals))
	for _, r := range spec.Signals {
		if r == nil {
			continue
		}
		routes = append(routes, &models.SignalRoute{
			EventType:    r.EventType,
			SignalName:   r.EffectiveSignalName(),
			Filter:       r.Filter,
			KeyExpr:      r.Key,
			InstanceExpr: r.Instance,
			Active:       true,
		})
	}

	return bindings, routes
}

// ArchiveWorkflow transitions a DRAFT|ACTIVE workflow to ARCHIVED.
// Sequence: deactivate schedules FIRST, then update workflow status. The
// reversed order from Activate is deliberate — if the second step fails,
// schedules are already off (safe: no overfire, just a transient status
// mismatch fixable by retry).
func (b *workflowBusiness) ArchiveWorkflow(ctx context.Context, id string) error {
	err := b.archiveWorkflow(ctx, id)
	b.metrics.RecordWorkflowLifecycle(ctx, "archive", err == nil)
	return err
}

func (b *workflowBusiness) archiveWorkflow(ctx context.Context, id string) error {
	// One transaction; only this version's schedules and trigger bindings
	// turn off, so archiving a superseded version never stops the live one.
	def, err := b.defRepo.ArchiveVersion(ctx, id)
	if err != nil {
		return classifyLifecycleErr(err)
	}
	util.Log(ctx).Info("workflow archived", "workflow_id", def.ID, "name", def.Name,
		"version", def.WorkflowVersion)
	return nil
}
