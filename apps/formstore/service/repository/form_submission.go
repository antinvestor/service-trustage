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

	"github.com/pitabwire/frame/v3/datastore"
	"github.com/pitabwire/frame/v3/datastore/pool"
	"github.com/pitabwire/frame/v3/security"

	"github.com/antinvestor/service-trustage/apps/formstore/service/models"
)

// FormSubmissionRepository manages form submission persistence.
type FormSubmissionRepository interface {
	Create(ctx context.Context, sub *models.FormSubmission) error
	GetByID(ctx context.Context, id string) (*models.FormSubmission, error)
	FindByIdempotencyKey(ctx context.Context, key string) (*models.FormSubmission, error)
	ListByFormID(ctx context.Context, formID string, limit, offset int) ([]*models.FormSubmission, error)
	Update(ctx context.Context, sub *models.FormSubmission) error
	SoftDelete(ctx context.Context, sub *models.FormSubmission) error
}

type formSubmissionRepository struct {
	datastore.BaseRepository[*models.FormSubmission]
}

// NewFormSubmissionRepository creates a new FormSubmissionRepository.
func NewFormSubmissionRepository(dbPool pool.Pool) FormSubmissionRepository {
	ctx := context.Background()

	return &formSubmissionRepository{
		BaseRepository: datastore.NewBaseRepository[*models.FormSubmission](
			ctx,
			dbPool,
			nil,
			func() *models.FormSubmission { return &models.FormSubmission{} },
		),
	}
}

func (r *formSubmissionRepository) Create(ctx context.Context, sub *models.FormSubmission) error {
	return r.BaseRepository.Create(ctx, sub)
}

func (r *formSubmissionRepository) GetByID(ctx context.Context, id string) (*models.FormSubmission, error) {
	return r.BaseRepository.GetByID(ctx, id)
}

func (r *formSubmissionRepository) FindByIdempotencyKey(
	ctx context.Context,
	key string,
) (*models.FormSubmission, error) {
	claims := security.ClaimsFromContext(ctx)
	if claims == nil || claims.GetTenantID() == "" {
		return nil, errors.New("find submission by idempotency key: no tenant in context")
	}

	// Primary, not replica: this lookup also follows a unique-key violation,
	// and a lagging replica would not have the conflicting row yet.
	db := r.BaseRepository.Pool().DB(ctx, false)

	var sub models.FormSubmission

	// Scoped like idx_fs_idempotency_partition. Frame's pool does not filter
	// rows by tenant here (no RLS policies are installed on this table).
	result := db.Where(
		"tenant_id = ? AND partition_id = ? AND idempotency_key = ? AND deleted_at IS NULL",
		claims.GetTenantID(), claims.GetPartitionID(), key,
	).First(&sub)

	if result.Error != nil {
		return nil, fmt.Errorf("find submission by idempotency key: %w", result.Error)
	}

	return &sub, nil
}

func (r *formSubmissionRepository) ListByFormID(
	ctx context.Context,
	formID string,
	limit, offset int,
) ([]*models.FormSubmission, error) {
	db := r.BaseRepository.Pool().DB(ctx, true)

	if limit <= 0 {
		limit = 20
	}

	if limit > maxListLimit {
		limit = maxListLimit
	}

	if offset < 0 {
		offset = 0
	}

	var subs []*models.FormSubmission

	result := db.Where(
		"form_id = ? AND deleted_at IS NULL",
		formID,
	).Order("created_at DESC").Limit(limit).Offset(offset).Find(&subs)

	if result.Error != nil {
		return nil, fmt.Errorf("list submissions by form_id: %w", result.Error)
	}

	return subs, nil
}

func (r *formSubmissionRepository) Update(ctx context.Context, sub *models.FormSubmission) error {
	_, err := r.BaseRepository.Update(ctx, sub)
	return err
}

func (r *formSubmissionRepository) SoftDelete(ctx context.Context, sub *models.FormSubmission) error {
	db := r.BaseRepository.Pool().DB(ctx, false)

	result := db.Delete(sub)
	if result.Error != nil {
		return fmt.Errorf("soft delete form submission: %w", result.Error)
	}

	return nil
}
