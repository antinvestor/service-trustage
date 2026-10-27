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
	"fmt"
	"time"

	"github.com/pitabwire/frame/v3/datastore"
	"github.com/pitabwire/frame/v3/datastore/pool"
	"github.com/pitabwire/frame/v3/security"
	"gorm.io/gorm"

	"github.com/antinvestor/service-trustage/apps/default/service/models"
)

// connectRouteLockKey serialises connect route registrations so the
// ownership and overlap checks see every committed route.
const connectRouteLockKey = "trustage.connect_routes"

// ConnectRouteGuard inspects every live route and the one being registered
// and returns an error to refuse the registration.
type ConnectRouteGuard func(existing []*models.ConnectRoute) error

// ConnectRouteRepository manages self-registered connect.call routes.
// Routes are platform-wide: every method reads and writes across tenants.
type ConnectRouteRepository interface {
	// Register upserts the route for route.Prefix inside a transaction that
	// holds a registration lock. guard runs first, over all live routes, and
	// its error aborts the registration unchanged. An existing route for the
	// prefix has its base URL replaced; its owner never changes.
	Register(ctx context.Context, route *models.ConnectRoute, guard ConnectRouteGuard) (*models.ConnectRoute, error)
	// ListAll returns every live route ordered by prefix.
	ListAll(ctx context.Context) ([]*models.ConnectRoute, error)
}

type connectRouteRepository struct {
	datastore.BaseRepository[*models.ConnectRoute]
}

// NewConnectRouteRepository creates a new ConnectRouteRepository.
func NewConnectRouteRepository(dbPool pool.Pool) ConnectRouteRepository {
	ctx := context.Background()

	return &connectRouteRepository{
		BaseRepository: datastore.NewBaseRepository[*models.ConnectRoute](
			ctx,
			dbPool,
			nil,
			func() *models.ConnectRoute { return &models.ConnectRoute{} },
		),
	}
}

func (r *connectRouteRepository) Register(
	ctx context.Context,
	route *models.ConnectRoute,
	guard ConnectRouteGuard,
) (*models.ConnectRoute, error) {
	db := r.BaseRepository.Pool().DB(security.SkipTenancyChecksOnClaims(ctx), false)

	var saved *models.ConnectRoute

	txErr := db.Transaction(func(tx *gorm.DB) error {
		var err error
		saved, err = registerConnectRoute(tx, route, guard)
		return err
	})
	if txErr != nil {
		return nil, txErr
	}

	return saved, nil
}

// registerConnectRoute runs the locked check-then-upsert inside tx.
func registerConnectRoute(
	tx *gorm.DB,
	route *models.ConnectRoute,
	guard ConnectRouteGuard,
) (*models.ConnectRoute, error) {
	if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtext(?))", connectRouteLockKey).Error; err != nil {
		return nil, fmt.Errorf("lock connect routes: %w", err)
	}

	var existing []*models.ConnectRoute
	if err := tx.Order("prefix ASC").Find(&existing).Error; err != nil {
		return nil, fmt.Errorf("list connect routes: %w", err)
	}

	if guard != nil {
		if err := guard(existing); err != nil {
			return nil, err
		}
	}

	for _, current := range existing {
		if current.Prefix == route.Prefix {
			return updateConnectRouteBaseURL(tx, current, route.BaseURL)
		}
	}

	if err := tx.Create(route).Error; err != nil {
		return nil, fmt.Errorf("create connect route %s: %w", route.Prefix, err)
	}

	return route, nil
}

// updateConnectRouteBaseURL points current at baseURL; a no-op when it
// already does. The owner never changes.
func updateConnectRouteBaseURL(
	tx *gorm.DB,
	current *models.ConnectRoute,
	baseURL string,
) (*models.ConnectRoute, error) {
	if current.BaseURL == baseURL {
		return current, nil
	}

	update := tx.Model(&models.ConnectRoute{}).
		Where("id = ?", current.ID).
		UpdateColumns(map[string]any{
			"base_url":    baseURL,
			"modified_at": time.Now().UTC(),
			"version":     gorm.Expr("version + 1"),
		})
	if update.Error != nil {
		return nil, fmt.Errorf("update connect route %s: %w", current.Prefix, update.Error)
	}

	reloaded := &models.ConnectRoute{}
	if err := tx.Where("id = ?", current.ID).First(reloaded).Error; err != nil {
		return nil, fmt.Errorf("reload connect route %s: %w", current.Prefix, err)
	}

	return reloaded, nil
}

func (r *connectRouteRepository) ListAll(ctx context.Context) ([]*models.ConnectRoute, error) {
	db := r.BaseRepository.Pool().DB(security.SkipTenancyChecksOnClaims(ctx), true)

	var routes []*models.ConnectRoute
	if err := db.Order("prefix ASC").Find(&routes).Error; err != nil {
		return nil, fmt.Errorf("list connect routes: %w", err)
	}

	return routes, nil
}
