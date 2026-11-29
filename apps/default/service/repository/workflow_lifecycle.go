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

package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/antinvestor/service-trustage/apps/default/service/models"
)

// ErrDefinitionTransition marks a lifecycle call the version's status does
// not allow (e.g. activating an ARCHIVED version).
var ErrDefinitionTransition = errors.New("workflow definition status transition not allowed")

// ActivationPlan is what activating a version writes besides its status: the
// next fire of each of its schedules, and its trigger bindings and signal
// routes.
type ActivationPlan struct {
	Fires    []ScheduleActivation
	Bindings []*models.TriggerBinding
	Routes   []*models.SignalRoute
}

// ActivationPlanner computes the plan from rows locked by the activation:
// def, its own schedules, and the currently active schedules of the name's
// other versions (whose pending fires the plan may carry over).
type ActivationPlanner func(
	def *models.WorkflowDefinition,
	own, othersActive []*models.ScheduleDefinition,
	now time.Time,
) (*ActivationPlan, error)

// lockVersions locks every version of def's name in its tenant and partition,
// in id order, so concurrent lifecycle calls on one name serialise (and
// cannot deadlock), and returns them.
func lockVersions(tx *gorm.DB, def *models.WorkflowDefinition) ([]*models.WorkflowDefinition, error) {
	var versions []*models.WorkflowDefinition
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("name = ? AND tenant_id = ? AND partition_id = ? AND deleted_at IS NULL",
			def.Name, def.TenantID, def.PartitionID).
		Order("id ASC").
		Find(&versions).Error
	if err != nil {
		return nil, fmt.Errorf("lock workflow versions: %w", err)
	}
	return versions, nil
}

// lockedTarget reads the definition id, then locks its name and returns the
// locked copy of the definition.
func lockedTarget(tx *gorm.DB, id string) (*models.WorkflowDefinition, error) {
	var probe models.WorkflowDefinition
	if err := tx.Where("id = ? AND deleted_at IS NULL", id).First(&probe).Error; err != nil {
		return nil, fmt.Errorf("get workflow %s: %w", id, err)
	}
	versions, err := lockVersions(tx, &probe)
	if err != nil {
		return nil, err
	}
	for _, v := range versions {
		if v.ID == id {
			return v, nil
		}
	}
	return nil, fmt.Errorf("get workflow %s: %w", id, gorm.ErrRecordNotFound)
}

// lockSchedules locks every schedule of def's name and splits them into def's
// own and the other versions' active ones.
func lockSchedules(
	tx *gorm.DB,
	def *models.WorkflowDefinition,
) ([]*models.ScheduleDefinition, []*models.ScheduleDefinition, error) {
	var scheds []*models.ScheduleDefinition
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("workflow_name = ? AND tenant_id = ? AND partition_id = ? AND deleted_at IS NULL",
			def.Name, def.TenantID, def.PartitionID).
		Order("id ASC").
		Find(&scheds).Error
	if err != nil {
		return nil, nil, fmt.Errorf("lock schedules: %w", err)
	}
	own := make([]*models.ScheduleDefinition, 0, len(scheds))
	others := make([]*models.ScheduleDefinition, 0, len(scheds))
	for _, sch := range scheds {
		switch {
		case sch.WorkflowVersion == def.WorkflowVersion:
			own = append(own, sch)
		case sch.Active:
			others = append(others, sch)
		}
	}
	return own, others, nil
}

// applyActivationTx writes an activation: other versions' schedules off and
// their ACTIVE definitions archived, def's schedules on, def ACTIVE, and def's
// trigger bindings and signal routes in force.
func applyActivationTx(tx *gorm.DB, def *models.WorkflowDefinition, p *ActivationPlan, now time.Time) error {
	err := tx.Exec(`
		UPDATE schedule_definitions
		   SET active = false, next_fire_at = NULL, modified_at = ?
		 WHERE workflow_name = ? AND workflow_version <> ?
		   AND tenant_id = ? AND partition_id = ?
		   AND active = true AND deleted_at IS NULL`,
		now, def.Name, def.WorkflowVersion, def.TenantID, def.PartitionID,
	).Error
	if err != nil {
		return fmt.Errorf("deactivate other versions' schedules: %w", err)
	}
	if err = activateScheduleRowsTx(tx, p.Fires, def.TenantID, def.PartitionID, now); err != nil {
		return fmt.Errorf("activate schedules: %w", err)
	}

	err = tx.Exec(`
		UPDATE workflow_definitions
		   SET status = ?, modified_at = ?
		 WHERE name = ? AND tenant_id = ? AND partition_id = ?
		   AND id <> ? AND status = ? AND deleted_at IS NULL`,
		models.WorkflowStatusArchived, now, def.Name, def.TenantID, def.PartitionID,
		def.ID, models.WorkflowStatusActive,
	).Error
	if err != nil {
		return fmt.Errorf("archive superseded versions: %w", err)
	}
	err = tx.Exec(`UPDATE workflow_definitions SET status = ?, modified_at = ? WHERE id = ?`,
		models.WorkflowStatusActive, now, def.ID).Error
	if err != nil {
		return fmt.Errorf("activate workflow: %w", err)
	}

	target := routingTargetOf(def)
	if err = replaceTriggerBindingsTx(tx, target, p.Bindings, now); err != nil {
		return fmt.Errorf("activate trigger bindings: %w", err)
	}
	if err = replaceSignalRoutesTx(tx, target, p.Routes, now); err != nil {
		return fmt.Errorf("activate signal routes: %w", err)
	}
	return nil
}

func routingTargetOf(def *models.WorkflowDefinition) WorkflowRoutingTarget {
	return WorkflowRoutingTarget{
		WorkflowName:    def.Name,
		WorkflowVersion: def.WorkflowVersion,
		TenantID:        def.TenantID,
		PartitionID:     def.PartitionID,
	}
}

// ActivateVersion makes the definition id the single ACTIVE version of its
// name, in one transaction:
//
//   - every version of the name is locked, so concurrent activations of one
//     name serialise and the last one wins;
//   - every other ACTIVE version is archived and its schedules are turned off;
//   - the version's schedules are turned on with the plan's next fires;
//   - its trigger bindings replace the name's, and its signal routes are set.
//
// Re-activating the ACTIVE version is allowed and repairs its schedules and
// routing. Activating an ARCHIVED version fails with ErrDefinitionTransition.
func (r *workflowDefinitionRepository) ActivateVersion(
	ctx context.Context,
	id string,
	plan ActivationPlanner,
) (*models.WorkflowDefinition, error) {
	var activated *models.WorkflowDefinition
	err := r.BaseRepository.Pool().DB(ctx, false).Transaction(func(tx *gorm.DB) error {
		def, err := lockedTarget(tx, id)
		if err != nil {
			return err
		}
		if transErr := def.TransitionTo(models.WorkflowStatusActive); transErr != nil {
			return fmt.Errorf("%w: %w", ErrDefinitionTransition, transErr)
		}

		own, others, err := lockSchedules(tx, def)
		if err != nil {
			return err
		}

		now := time.Now().UTC()
		p, err := plan(def, own, others, now)
		if err != nil {
			return err
		}

		if err = applyActivationTx(tx, def, p, now); err != nil {
			return err
		}

		def.ModifiedAt = now
		activated = def
		return nil
	})
	if err != nil {
		return nil, err
	}
	return activated, nil
}

// ArchiveVersion archives the definition id in one transaction, turning off
// only that version's schedules and trigger bindings. Other versions of the
// name, the live one in particular, keep theirs. Its signal routes stay in
// force for instances still running on it. Archiving an ARCHIVED version is a
// no-op.
func (r *workflowDefinitionRepository) ArchiveVersion(
	ctx context.Context,
	id string,
) (*models.WorkflowDefinition, error) {
	var archived *models.WorkflowDefinition
	err := r.BaseRepository.Pool().DB(ctx, false).Transaction(func(tx *gorm.DB) error {
		def, err := lockedTarget(tx, id)
		if err != nil {
			return err
		}
		if transErr := def.TransitionTo(models.WorkflowStatusArchived); transErr != nil {
			return fmt.Errorf("%w: %w", ErrDefinitionTransition, transErr)
		}

		now := time.Now().UTC()
		err = tx.Exec(`
			UPDATE schedule_definitions
			   SET active = false, next_fire_at = NULL, modified_at = ?
			 WHERE workflow_name = ? AND workflow_version = ?
			   AND tenant_id = ? AND partition_id = ? AND deleted_at IS NULL`,
			now, def.Name, def.WorkflowVersion, def.TenantID, def.PartitionID,
		).Error
		if err != nil {
			return fmt.Errorf("deactivate schedules: %w", err)
		}
		err = tx.Exec(`
			UPDATE trigger_bindings
			   SET active = false, modified_at = ?
			 WHERE workflow_name = ? AND workflow_version = ?
			   AND tenant_id = ? AND partition_id = ?
			   AND active = true AND deleted_at IS NULL`,
			now, def.Name, def.WorkflowVersion, def.TenantID, def.PartitionID,
		).Error
		if err != nil {
			return fmt.Errorf("deactivate trigger bindings: %w", err)
		}
		err = tx.Exec(`UPDATE workflow_definitions SET status = ?, modified_at = ? WHERE id = ?`,
			models.WorkflowStatusArchived, now, def.ID).Error
		if err != nil {
			return fmt.Errorf("archive workflow: %w", err)
		}

		def.ModifiedAt = now
		archived = def
		return nil
	})
	if err != nil {
		return nil, err
	}
	return archived, nil
}
