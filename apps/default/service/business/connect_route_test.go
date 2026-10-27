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

//nolint:testpackage // package-local tests exercise unexported route validators intentionally.
package business

import (
	"context"
	"testing"

	"github.com/pitabwire/frame/v3/security"
	"github.com/pitabwire/frame/v3/tenancy"
	"github.com/stretchr/testify/require"

	"github.com/antinvestor/service-trustage/apps/default/service/models"
	"github.com/antinvestor/service-trustage/apps/default/service/repository"
	"github.com/antinvestor/service-trustage/connector/adapters"
)

const testConnectRouteHosts = "*.svc,*.svc.cluster.local,gateway.internal"

func TestValidateConnectRoutePrefix(t *testing.T) {
	t.Parallel()

	valid := []string{"stawi.v1.", "stawi.", "loans.v1.", "a_b.c1.d_2."}
	for _, prefix := range valid {
		require.NoError(t, validateConnectRoutePrefix(prefix), prefix)
	}

	invalid := []string{
		"", ".", "stawi.v1", "stawi.v1.GroupService", "Stawi.v1.", "1stawi.", "stawi..v1.",
		"stawi.v1.*", "stawi v1.", "stawi/v1.",
	}
	for _, prefix := range invalid {
		require.ErrorIs(t, validateConnectRoutePrefix(prefix), ErrConnectRouteInvalid, prefix)
	}
}

func TestNormaliseConnectRouteBaseURL(t *testing.T) {
	t.Parallel()

	cases := []struct {
		raw, base, host string
	}{
		{"http://stawi.svc", "http://stawi.svc", "stawi.svc"},
		{"http://stawi.svc/", "http://stawi.svc", "stawi.svc"},
		{"HTTPS://Stawi.Fintech.SVC:8443", "https://stawi.fintech.svc:8443", "stawi.fintech.svc"},
	}
	for _, tc := range cases {
		base, host, err := normaliseConnectRouteBaseURL(tc.raw)
		require.NoError(t, err, tc.raw)
		require.Equal(t, tc.base, base, tc.raw)
		require.Equal(t, tc.host, host, tc.raw)
	}

	invalid := []string{
		"",
		"stawi.svc",
		"//stawi.svc",
		"ftp://stawi.svc",
		"http://user:pass@stawi.svc",
		"http://user@stawi.svc",
		"http://stawi.svc?x=1",
		"http://stawi.svc?",
		"http://stawi.svc#frag",
		"http://stawi.svc/api",
		"http://stawi.svc/../",
		"http://[::1]:80",
		"http:stawi.svc",
		"http:// stawi.svc",
	}
	for _, raw := range invalid {
		_, _, err := normaliseConnectRouteBaseURL(raw)
		require.ErrorIs(t, err, ErrConnectRouteInvalid, raw)
	}
}

func TestParseConnectRouteHostsAndMatch(t *testing.T) {
	t.Parallel()

	hosts, err := ParseConnectRouteHosts(" *.svc , *.SVC.cluster.local,, gateway.internal ")
	require.NoError(t, err)
	require.Equal(t, []string{"*.svc", "*.svc.cluster.local", "gateway.internal"}, hosts)

	b := &connectRouteBusiness{hosts: hosts}
	for _, host := range []string{"stawi.svc", "stawi.fintech.svc", "stawi.fintech.svc.cluster.local", "gateway.internal"} {
		require.True(t, b.hostAllowed(host), host)
	}
	for _, host := range []string{"svc", ".svc", "stawi.svc.evil.com", "evil.com", "x.gateway.internal", "127.0.0.1"} {
		require.False(t, b.hostAllowed(host), host)
	}

	for _, bad := range []string{"*", "*.", "**.svc", "*.svc.", "a*.svc", "host:80", "http://x.svc", ".svc"} {
		_, parseErr := ParseConnectRouteHosts(bad)
		require.Error(t, parseErr, bad)
	}

	none, err := ParseConnectRouteHosts("")
	require.NoError(t, err)
	require.Empty(t, none)
}

func serviceCtx(subject string) context.Context {
	claims := &security.AuthenticationClaims{
		TenantID:    "platform-tenant",
		PartitionID: "platform-partition",
		Roles:       []string{security.ConstantSystemInternalRole},
	}
	claims.Subject = subject
	return claims.ClaimsToContext(context.Background())
}

func (s *BusinessSuite) connectRouteBusiness(operator string) ConnectRouteBusiness {
	routes, err := adapters.ParseConnectRoutes(operator)
	s.Require().NoError(err)

	biz, err := NewConnectRouteBusiness(repository.NewConnectRouteRepository(s.dbPool), routes, testConnectRouteHosts)
	s.Require().NoError(err)

	return biz
}

func (s *BusinessSuite) TestConnectRoute_RegisterAndOwnerReRegisters() {
	biz := s.connectRouteBusiness("")
	ctx := serviceCtx("svc-fintech")

	route, err := biz.RegisterConnectRoute(ctx, "stawi.v1.", "http://stawi.fintech.svc:80/")
	s.Require().NoError(err)
	s.Equal("stawi.v1.", route.Prefix)
	s.Equal("http://stawi.fintech.svc:80", route.BaseURL)
	s.Equal("svc-fintech", route.Owner)
	firstID := route.ID

	again, err := biz.RegisterConnectRoute(ctx, "stawi.v1.", "http://stawi.fintech.svc:80")
	s.Require().NoError(err)
	s.Equal(firstID, again.ID, "re-registering the same route is idempotent")

	moved, err := biz.RegisterConnectRoute(ctx, "stawi.v1.", "http://stawi-v2.fintech.svc:8080")
	s.Require().NoError(err)
	s.Equal(firstID, moved.ID)
	s.Equal("http://stawi-v2.fintech.svc:8080", moved.BaseURL, "the owner may move its route")
	s.Equal("svc-fintech", moved.Owner)

	// The owner may also register a nested or enclosing prefix of its own.
	_, err = biz.RegisterConnectRoute(ctx, "stawi.v1.admin.", "http://stawi-admin.fintech.svc")
	s.Require().NoError(err)

	listing, err := biz.ListConnectRoutes(ctx)
	s.Require().NoError(err)
	s.Require().Len(listing.Registered, 2)
	s.Equal("stawi.v1.", listing.Registered[0].Prefix)
	s.Equal("http://stawi-v2.fintech.svc:8080", listing.Registered[0].BaseURL)
	s.Equal("stawi.v1.admin.", listing.Registered[1].Prefix)
}

func (s *BusinessSuite) TestConnectRoute_AnotherOwnerIsRefused() {
	biz := s.connectRouteBusiness("")

	_, err := biz.RegisterConnectRoute(serviceCtx("svc-fintech"), "stawi.v1.", "http://stawi.svc")
	s.Require().NoError(err)

	intruder := serviceCtx("svc-other")
	cases := map[string]string{
		"same prefix":      "stawi.v1.",
		"nested prefix":    "stawi.v1.groups.",
		"enclosing prefix": "stawi.",
	}
	for name, prefix := range cases {
		_, err = biz.RegisterConnectRoute(intruder, prefix, "http://evil.svc")
		s.Require().ErrorIs(err, ErrConnectRouteForbidden, name)
	}

	listing, err := biz.ListConnectRoutes(intruder)
	s.Require().NoError(err)
	s.Require().Len(listing.Registered, 1)
	s.Equal("http://stawi.svc", listing.Registered[0].BaseURL, "the owner's route is untouched")
	s.Equal("svc-fintech", listing.Registered[0].Owner)

	// A disjoint prefix is free to claim.
	_, err = biz.RegisterConnectRoute(intruder, "stawiplus.v1.", "http://other.svc")
	s.Require().NoError(err)
}

func (s *BusinessSuite) TestConnectRoute_CallerMustBeInternalService() {
	biz := s.connectRouteBusiness("")

	_, err := biz.RegisterConnectRoute(context.Background(), "stawi.v1.", "http://stawi.svc")
	s.Require().ErrorIs(err, ErrConnectRouteForbidden, "no claims")

	_, err = biz.RegisterConnectRoute(s.tenantCtx(), "stawi.v1.", "http://stawi.svc")
	s.Require().ErrorIs(err, ErrConnectRouteForbidden, "a person is refused")

	_, err = biz.RegisterConnectRoute(serviceCtx(""), "stawi.v1.", "http://stawi.svc")
	s.Require().ErrorIs(err, ErrConnectRouteForbidden, "an internal caller without a subject is refused")

	listing, err := biz.ListConnectRoutes(s.tenantCtx())
	s.Require().NoError(err)
	s.Empty(listing.Registered)
}

func (s *BusinessSuite) TestConnectRoute_InputGuards() {
	biz := s.connectRouteBusiness("")
	ctx := serviceCtx("svc-fintech")

	_, err := biz.RegisterConnectRoute(ctx, "stawi.v1", "http://stawi.svc")
	s.Require().ErrorIs(err, ErrConnectRouteInvalid, "prefix without the trailing dot")

	_, err = biz.RegisterConnectRoute(ctx, "stawi.v1.", "http://admin:secret@stawi.svc")
	s.Require().ErrorIs(err, ErrConnectRouteInvalid, "userinfo")

	_, err = biz.RegisterConnectRoute(ctx, "stawi.v1.", "http://stawi.svc?token=x")
	s.Require().ErrorIs(err, ErrConnectRouteInvalid, "query")

	_, err = biz.RegisterConnectRoute(ctx, "stawi.v1.", "https://attacker.example.com")
	s.Require().ErrorIs(err, ErrConnectRouteForbidden, "host not allowlisted")

	_, err = biz.RegisterConnectRoute(ctx, "stawi.v1.", "http://10.0.0.5:80")
	s.Require().ErrorIs(err, ErrConnectRouteForbidden, "IP address not allowlisted")

	listing, err := biz.ListConnectRoutes(ctx)
	s.Require().NoError(err)
	s.Empty(listing.Registered, "nothing refused is stored")
}

func (s *BusinessSuite) TestConnectRoute_OperatorRoutesTakePrecedence() {
	biz := s.connectRouteBusiness("stawi.v1.=http://stawi.svc:80,finance.=http://finance.svc")
	ctx := serviceCtx("svc-fintech")

	_, err := biz.RegisterConnectRoute(ctx, "stawi.v1.", "http://elsewhere.svc")
	s.Require().ErrorIs(err, ErrConnectRouteOperatorConflict, "same prefix, different target")

	_, err = biz.RegisterConnectRoute(ctx, "finance.v1.", "http://finance.svc")
	s.Require().ErrorIs(err, ErrConnectRouteOperatorConflict, "shadowed by an operator prefix")

	_, err = biz.RegisterConnectRoute(ctx, "stawi.", "http://stawi.svc:80")
	s.Require().ErrorIs(err, ErrConnectRouteOperatorConflict, "would shadow an operator prefix")

	route, err := biz.RegisterConnectRoute(ctx, "stawi.v1.", "http://stawi.svc:80/")
	s.Require().NoError(err, "repeating the operator route exactly is accepted")
	s.Equal("http://stawi.svc:80", route.BaseURL)

	listing, err := biz.ListConnectRoutes(ctx)
	s.Require().NoError(err)
	s.Len(listing.Operator, 2)
	s.Require().Len(listing.Registered, 1)
}

func (s *BusinessSuite) TestConnectRoute_TableIsNotTenantScoped() {
	biz := s.connectRouteBusiness("")

	_, err := biz.RegisterConnectRoute(serviceCtx("svc-fintech"), "stawi.v1.", "http://stawi.svc")
	s.Require().NoError(err)

	// A reader bound to a different tenant still sees the platform route:
	// connect.call resolves routes for every tenant's workflows.
	other := &security.AuthenticationClaims{TenantID: "another-tenant", PartitionID: "another-partition"}
	other.Subject = "someone"

	rows, err := repository.NewConnectRouteRepository(s.dbPool).ListAll(other.ClaimsToContext(context.Background()))
	s.Require().NoError(err)
	s.Require().Len(rows, 1)
	s.Equal("stawi.v1.", rows[0].Prefix)

	enrolled, err := tenancy.EnrolledModels(s.adminPool.DB(context.Background(), false),
		[]any{&models.ConnectRoute{}})
	s.Require().NoError(err)
	s.Empty(enrolled, "connect_routes opts out of RLS")

	var stored models.ConnectRoute
	s.Require().NoError(s.adminPool.DB(context.Background(), true).First(&stored).Error)
	s.Equal("platform-tenant", stored.TenantID, "the registrant's tenancy is recorded")
}
