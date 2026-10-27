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

package adapters

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"
)

// ConnectRouteSource supplies routes registered at runtime, consulted after
// the operator's TRUSTAGE_CONNECT_ROUTES.
type ConnectRouteSource interface {
	// ResolveConnectRoute returns the base URL of the longest registered
	// prefix matching service.
	ResolveConnectRoute(ctx context.Context, service string) (string, bool, error)
}

// ConnectRouteLoader reads every registered route.
type ConnectRouteLoader func(ctx context.Context) (ConnectRoutes, error)

const (
	// DefaultConnectRouteTTL is how long a loaded routing table is served
	// before the next lookup reloads it.
	DefaultConnectRouteTTL = 30 * time.Second
	// DefaultConnectRouteMissRefresh is the minimum age of the table before
	// a lookup that matches nothing reloads it early, so a freshly
	// registered route is picked up without waiting a full TTL while a
	// stream of unroutable calls cannot hammer the database.
	DefaultConnectRouteMissRefresh = 5 * time.Second
)

// CachedConnectRouteSource serves registered routes from an in-process
// table that is reloaded lazily on use: when older than the TTL, or on a
// miss once older than the miss-refresh interval. There is no background
// refresh, so every replica converges on the database within one TTL of
// its next lookup. When a reload fails a previously loaded table keeps
// serving; with none the lookup fails.
type CachedConnectRouteSource struct {
	load        ConnectRouteLoader
	ttl         time.Duration
	missRefresh time.Duration
	now         func() time.Time

	mu       sync.Mutex
	routes   ConnectRoutes
	loadedAt time.Time
	loaded   bool
}

// CachedConnectRouteOption configures a CachedConnectRouteSource.
type CachedConnectRouteOption func(*CachedConnectRouteSource)

// WithConnectRouteTTL overrides DefaultConnectRouteTTL.
func WithConnectRouteTTL(ttl time.Duration) CachedConnectRouteOption {
	return func(s *CachedConnectRouteSource) { s.ttl = ttl }
}

// WithConnectRouteMissRefresh overrides DefaultConnectRouteMissRefresh.
func WithConnectRouteMissRefresh(d time.Duration) CachedConnectRouteOption {
	return func(s *CachedConnectRouteSource) { s.missRefresh = d }
}

// WithConnectRouteClock overrides the clock (tests).
func WithConnectRouteClock(now func() time.Time) CachedConnectRouteOption {
	return func(s *CachedConnectRouteSource) { s.now = now }
}

// NewCachedConnectRouteSource creates a lazily refreshed route source.
func NewCachedConnectRouteSource(
	load ConnectRouteLoader,
	opts ...CachedConnectRouteOption,
) *CachedConnectRouteSource {
	s := &CachedConnectRouteSource{
		load:        load,
		ttl:         DefaultConnectRouteTTL,
		missRefresh: DefaultConnectRouteMissRefresh,
		now:         time.Now,
	}
	for _, opt := range opts {
		opt(s)
	}

	return s
}

// ResolveConnectRoute implements ConnectRouteSource.
func (s *CachedConnectRouteSource) ResolveConnectRoute(
	ctx context.Context,
	service string,
) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.loaded || s.age() >= s.ttl {
		if err := s.reload(ctx); err != nil && !s.loaded {
			return "", false, err
		}
	}

	if base, ok := s.routes.Resolve(service); ok {
		return base, true, nil
	}

	if s.age() < s.missRefresh {
		return "", false, nil
	}

	if err := s.reload(ctx); err != nil {
		return "", false, err
	}

	base, ok := s.routes.Resolve(service)

	return base, ok, nil
}

func (s *CachedConnectRouteSource) age() time.Duration {
	return s.now().Sub(s.loadedAt)
}

// reload replaces the table. On failure the previous table is kept and its
// age is left alone, so the next lookup tries again.
func (s *CachedConnectRouteSource) reload(ctx context.Context) error {
	routes, err := s.load(ctx)
	if err != nil {
		return err
	}

	s.routes = sortConnectRoutes(routes)
	s.loadedAt = s.now()
	s.loaded = true

	return nil
}

// sortConnectRoutes orders routes longest prefix first, ties by prefix, and
// trims trailing slashes from base URLs.
func sortConnectRoutes(routes ConnectRoutes) ConnectRoutes {
	sorted := make(ConnectRoutes, 0, len(routes))
	for _, route := range routes {
		sorted = append(sorted, ConnectRoute{Prefix: route.Prefix, BaseURL: strings.TrimRight(route.BaseURL, "/")})
	}

	sort.SliceStable(sorted, func(i, j int) bool {
		if len(sorted[i].Prefix) != len(sorted[j].Prefix) {
			return len(sorted[i].Prefix) > len(sorted[j].Prefix)
		}
		return sorted[i].Prefix < sorted[j].Prefix
	})

	return sorted
}
