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

	"github.com/pitabwire/frame/v2/datastore"
	"github.com/pitabwire/frame/v2/datastore/pool"
	"github.com/pitabwire/frame/v2/security"
	"gorm.io/gorm"

	"github.com/antinvestor/service-trustage/apps/default/service/models"
)

// RetentionSweep describes one reaper pass.
//
// TenantID narrows the pass to a tenant that overrides the global default;
// ExcludeTenantIDs is how the global pass leaves those tenants alone, so a
// tenant that keeps data longer than the deployment default is never reaped
// early by the default sweep.
type RetentionSweep struct {
	Before           time.Time
	Limit            int
	TenantID         string
	ExcludeTenantIDs []string
}

// defaultSweepLimit bounds one reaper pass when the caller sets no limit.
const defaultSweepLimit = 100

func (s RetentionSweep) limit() int {
	if s.Limit <= 0 {
		return defaultSweepLimit
	}

	return s.Limit
}

// apply adds the tenant scoping clauses to a query.
func (s RetentionSweep) apply(db *gorm.DB) *gorm.DB {
	if s.TenantID != "" {
		db = db.Where("tenant_id = ?", s.TenantID)
	}

	if len(s.ExcludeTenantIDs) > 0 {
		db = db.Where("tenant_id NOT IN ?", s.ExcludeTenantIDs)
	}

	return db
}

// TenantRetentionRepository stores per-tenant retention overrides.
type TenantRetentionRepository interface {
	Upsert(ctx context.Context, policy *models.TenantRetentionPolicy) error
	GetByTenant(ctx context.Context, tenantID string) (*models.TenantRetentionPolicy, error)
	// ListAll returns every tenant's override. The reaper runs across tenants,
	// so this query is deliberately not tenant-scoped.
	ListAll(ctx context.Context) ([]*models.TenantRetentionPolicy, error)
}

type tenantRetentionRepository struct {
	datastore.BaseRepository[*models.TenantRetentionPolicy]
}

// NewTenantRetentionRepository creates a new TenantRetentionRepository.
func NewTenantRetentionRepository(dbPool pool.Pool) TenantRetentionRepository {
	ctx := context.Background()

	return &tenantRetentionRepository{
		BaseRepository: datastore.NewBaseRepository[*models.TenantRetentionPolicy](
			ctx,
			dbPool,
			nil,
			func() *models.TenantRetentionPolicy { return &models.TenantRetentionPolicy{} },
		),
	}
}

// ErrTenantUnknown is returned when a retention policy names no tenant and the
// context carries no claims to take one from.
var ErrTenantUnknown = errors.New("tenant retention policy requires a tenant")

func (r *tenantRetentionRepository) Upsert(
	ctx context.Context,
	policy *models.TenantRetentionPolicy,
) error {
	if policy.TenantID == "" {
		claims := security.ClaimsFromContext(ctx)
		if claims == nil || claims.TenantID == "" {
			return ErrTenantUnknown
		}

		policy.TenantID = claims.TenantID
	}

	existing, err := r.GetByTenant(ctx, policy.TenantID)
	if err != nil {
		return err
	}

	if existing == nil {
		if createErr := r.BaseRepository.Create(ctx, policy); createErr != nil {
			return fmt.Errorf("create tenant retention policy: %w", createErr)
		}

		return nil
	}

	db := r.BaseRepository.Pool().DB(ctx, false)

	result := db.Model(&models.TenantRetentionPolicy{}).
		Where("id = ?", existing.ID).
		UpdateColumns(map[string]any{
			"instance_retention_hours": policy.InstanceRetentionHours,
			"timeline_retention_hours": policy.TimelineRetentionHours,
			"reason":                   policy.Reason,
		})
	if result.Error != nil {
		return fmt.Errorf("update tenant retention policy: %w", result.Error)
	}

	return nil
}

func (r *tenantRetentionRepository) GetByTenant(
	ctx context.Context,
	tenantID string,
) (*models.TenantRetentionPolicy, error) {
	db := r.BaseRepository.Pool().DB(ctx, true)

	var policy models.TenantRetentionPolicy

	result := db.Where("tenant_id = ? AND deleted_at IS NULL", tenantID).
		Order("created_at DESC").
		Limit(1).
		Find(&policy)
	if result.Error != nil {
		return nil, fmt.Errorf("get tenant retention policy: %w", result.Error)
	}

	if result.RowsAffected == 0 {
		return nil, nil //nolint:nilnil // absent override is not an error
	}

	return &policy, nil
}

func (r *tenantRetentionRepository) ListAll(
	ctx context.Context,
) ([]*models.TenantRetentionPolicy, error) {
	db := r.BaseRepository.Pool().DB(ctx, true)

	var policies []*models.TenantRetentionPolicy

	result := db.Where("deleted_at IS NULL").
		Order("tenant_id ASC").
		Limit(maxListLimit).
		Find(&policies)
	if result.Error != nil {
		return nil, fmt.Errorf("list tenant retention policies: %w", result.Error)
	}

	return policies, nil
}
