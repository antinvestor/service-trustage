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

package adapters_test

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/antinvestor/service-trustage/connector"
	"github.com/antinvestor/service-trustage/connector/adapters"
)

// routeTable is a mutable registered-route table standing in for the DB.
type routeTable struct {
	mu     sync.Mutex
	routes adapters.ConnectRoutes
	err    error
	loads  int
}

func (r *routeTable) set(routes adapters.ConnectRoutes, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.routes = routes
	r.err = err
}

func (r *routeTable) load(_ context.Context) (adapters.ConnectRoutes, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.loads++
	if r.err != nil {
		return nil, r.err
	}
	return append(adapters.ConnectRoutes(nil), r.routes...), nil
}

type fakeClock struct{ now time.Time }

func (c *fakeClock) Now() time.Time          { return c.now }
func (c *fakeClock) Advance(d time.Duration) { c.now = c.now.Add(d) }
func newFakeClock() *fakeClock               { return &fakeClock{now: time.Unix(1_700_000_000, 0)} }
func resolve(t *testing.T, s adapters.ConnectRouteSource, service string) (string, bool) {
	t.Helper()
	base, ok, err := s.ResolveConnectRoute(context.Background(), service)
	require.NoError(t, err)
	return base, ok
}

func newSource(table *routeTable, clock *fakeClock) *adapters.CachedConnectRouteSource {
	return adapters.NewCachedConnectRouteSource(table.load,
		adapters.WithConnectRouteTTL(30*time.Second),
		adapters.WithConnectRouteMissRefresh(5*time.Second),
		adapters.WithConnectRouteClock(clock.Now),
	)
}

func TestCachedConnectRouteSource_LongestPrefixWins(t *testing.T) {
	table := &routeTable{routes: adapters.ConnectRoutes{
		{Prefix: "stawi.", BaseURL: "http://general.svc/"},
		{Prefix: "stawi.v1.", BaseURL: "http://specific.svc"},
	}}
	src := newSource(table, newFakeClock())

	base, ok := resolve(t, src, "stawi.v1.GroupService")
	require.True(t, ok)
	require.Equal(t, "http://specific.svc", base)

	base, ok = resolve(t, src, "stawi.v2.GroupService")
	require.True(t, ok)
	require.Equal(t, "http://general.svc", base, "trailing slash trimmed")
}

func TestCachedConnectRouteSource_ServesCacheWithinTTLAndReloadsAfter(t *testing.T) {
	table := &routeTable{routes: adapters.ConnectRoutes{{Prefix: "stawi.v1.", BaseURL: "http://old.svc"}}}
	clock := newFakeClock()
	src := newSource(table, clock)

	base, _ := resolve(t, src, "stawi.v1.GroupService")
	require.Equal(t, "http://old.svc", base)
	require.Equal(t, 1, table.loads)

	table.set(adapters.ConnectRoutes{{Prefix: "stawi.v1.", BaseURL: "http://new.svc"}}, nil)

	clock.Advance(29 * time.Second)
	base, _ = resolve(t, src, "stawi.v1.GroupService")
	require.Equal(t, "http://old.svc", base, "a hit inside the TTL is served from cache")
	require.Equal(t, 1, table.loads)

	clock.Advance(time.Second)
	base, _ = resolve(t, src, "stawi.v1.GroupService")
	require.Equal(t, "http://new.svc", base, "the first lookup past the TTL reloads")
	require.Equal(t, 2, table.loads)
}

func TestCachedConnectRouteSource_MissReloadsAfterMissRefresh(t *testing.T) {
	table := &routeTable{}
	clock := newFakeClock()
	src := newSource(table, clock)

	_, ok := resolve(t, src, "loans.v1.LoanService")
	require.False(t, ok)
	require.Equal(t, 1, table.loads)

	table.set(adapters.ConnectRoutes{{Prefix: "loans.v1.", BaseURL: "http://loans.svc"}}, nil)

	clock.Advance(4 * time.Second)
	_, ok = resolve(t, src, "loans.v1.LoanService")
	require.False(t, ok, "misses inside the miss-refresh window do not hit the database")
	require.Equal(t, 1, table.loads)

	clock.Advance(time.Second)
	base, ok := resolve(t, src, "loans.v1.LoanService")
	require.True(t, ok, "a miss past the miss-refresh window reloads and finds the new route")
	require.Equal(t, "http://loans.svc", base)
	require.Equal(t, 2, table.loads)
}

func TestCachedConnectRouteSource_LoadFailure(t *testing.T) {
	boom := errors.New("db down")

	t.Run("no table yet fails the lookup", func(t *testing.T) {
		table := &routeTable{err: boom}
		src := newSource(table, newFakeClock())

		_, _, err := src.ResolveConnectRoute(context.Background(), "stawi.v1.GroupService")
		require.ErrorIs(t, err, boom)
	})

	t.Run("a stale table keeps serving hits", func(t *testing.T) {
		table := &routeTable{routes: adapters.ConnectRoutes{{Prefix: "stawi.v1.", BaseURL: "http://stawi.svc"}}}
		clock := newFakeClock()
		src := newSource(table, clock)
		resolve(t, src, "stawi.v1.GroupService")

		table.set(nil, boom)
		clock.Advance(time.Minute)

		base, ok := resolve(t, src, "stawi.v1.GroupService")
		require.True(t, ok)
		require.Equal(t, "http://stawi.svc", base)
		require.Equal(t, 2, table.loads, "the reload was attempted")
	})
}

func TestConnectCall_OperatorRouteBeatsRegistered(t *testing.T) {
	operator, operatorRec := connectServer(t, http.StatusOK, "application/json", `{"from":"operator"}`)
	registered, registeredRec := connectServer(t, http.StatusOK, "application/json", `{"from":"registered"}`)

	parsed, err := adapters.ParseConnectRoutes("stawi.=" + operator.URL)
	require.NoError(t, err)

	// The registered prefix is longer, yet the operator route still wins.
	table := &routeTable{routes: adapters.ConnectRoutes{
		{Prefix: "stawi.v1.", BaseURL: registered.URL},
		{Prefix: "loans.v1.", BaseURL: registered.URL},
	}}
	adapter := adapters.NewConnectCallAdapter(&http.Client{}, parsed,
		adapters.WithRegisteredConnectRoutes(newSource(table, newFakeClock())))

	resp, execErr := adapter.Execute(context.Background(),
		connectInput("stawi.v1.GroupService", "Get", map[string]any{}))
	require.Nil(t, execErr)
	require.Equal(t, "operator", resp.Output["from"])
	require.True(t, operatorRec.callSeen)
	require.False(t, registeredRec.callSeen)

	resp, execErr = adapter.Execute(context.Background(),
		connectInput("loans.v1.LoanService", "Get", map[string]any{}))
	require.Nil(t, execErr)
	require.Equal(t, "registered", resp.Output["from"], "no operator route: the registered one serves")
	require.Equal(t, "/loans.v1.LoanService/Get", registeredRec.path)
}

func TestConnectCall_RegisteredRoutesUnavailableIsRetryable(t *testing.T) {
	table := &routeTable{err: errors.New("db down")}
	adapter := adapters.NewConnectCallAdapter(&http.Client{}, nil,
		adapters.WithRegisteredConnectRoutes(newSource(table, newFakeClock())))

	_, execErr := adapter.Execute(context.Background(),
		connectInput("stawi.v1.GroupService", "Get", map[string]any{}))
	require.NotNil(t, execErr)
	require.Equal(t, "CONNECT_ROUTES_UNAVAILABLE", execErr.Code)
	require.Equal(t, connector.ErrorExternalDependency, execErr.Class)
}

func TestConnectCall_NoOperatorOrRegisteredRouteFails(t *testing.T) {
	adapter := adapters.NewConnectCallAdapter(&http.Client{}, nil,
		adapters.WithRegisteredConnectRoutes(newSource(&routeTable{}, newFakeClock())))

	_, execErr := adapter.Execute(context.Background(),
		connectInput("stawi.v1.GroupService", "Get", map[string]any{}))
	require.NotNil(t, execErr)
	require.Equal(t, "CONNECT_NO_ROUTE", execErr.Code)
	require.Equal(t, connector.ErrorFatal, execErr.Class)
}
