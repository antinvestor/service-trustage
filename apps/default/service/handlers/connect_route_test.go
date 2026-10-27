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

//nolint:testpackage // package-local tests share transport helpers.
package handlers

import (
	"context"
	"fmt"
	"testing"

	"connectrpc.com/connect/v2"
	"github.com/pitabwire/frame/v3/security"
	"github.com/stretchr/testify/require"

	"github.com/antinvestor/service-trustage/apps/default/service/business"
	"github.com/antinvestor/service-trustage/apps/default/service/models"
	"github.com/antinvestor/service-trustage/connector/adapters"
	workflowv1 "github.com/antinvestor/service-trustage/gen/go/workflow/v1"
)

type fakeConnectRouteBusiness struct {
	registerErr error
	listing     *business.ConnectRouteListing
}

func (f *fakeConnectRouteBusiness) RegisterConnectRoute(
	_ context.Context, prefix, baseURL string,
) (*models.ConnectRoute, error) {
	if f.registerErr != nil {
		return nil, f.registerErr
	}
	return &models.ConnectRoute{Prefix: prefix, BaseURL: baseURL, Owner: "svc-fintech"}, nil
}

func (f *fakeConnectRouteBusiness) ListConnectRoutes(_ context.Context) (*business.ConnectRouteListing, error) {
	return f.listing, nil
}

func authedCtx() context.Context {
	claims := &security.AuthenticationClaims{TenantID: "tenant", PartitionID: "partition"}
	claims.Subject = "svc-fintech"
	return claims.ClaimsToContext(context.Background())
}

func TestRegisterConnectRoute_Transport(t *testing.T) {
	t.Parallel()

	req := &workflowv1.RegisterConnectRouteRequest{Prefix: "stawi.v1.", BaseUrl: "http://stawi.svc"}

	_, err := NewWorkflowConnectServer(nil).RegisterConnectRoute(authedCtx(), req)
	require.Equal(t, connect.CodeUnimplemented, connect.CodeOf(err), "not wired")

	server := NewWorkflowConnectServer(nil, WithConnectRouteBusiness(&fakeConnectRouteBusiness{}))

	_, err = server.RegisterConnectRoute(context.Background(), req)
	require.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))

	_, err = server.RegisterConnectRoute(authedCtx(), &workflowv1.RegisterConnectRouteRequest{Prefix: "stawi.v1."})
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))

	resp, err := server.RegisterConnectRoute(authedCtx(), req)
	require.NoError(t, err)
	require.Equal(t, "stawi.v1.", resp.GetRoute().GetPrefix())
	require.Equal(t, "svc-fintech", resp.GetRoute().GetOwner())
	require.Equal(t, workflowv1.ConnectRouteSource_CONNECT_ROUTE_SOURCE_REGISTERED, resp.GetRoute().GetSource())

	refused := NewWorkflowConnectServer(nil, WithConnectRouteBusiness(&fakeConnectRouteBusiness{
		registerErr: fmt.Errorf("%w: owned elsewhere", business.ErrConnectRouteForbidden),
	}))
	_, err = refused.RegisterConnectRoute(authedCtx(), req)
	require.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
}

func TestListConnectRoutes_OperatorRoutesFirst(t *testing.T) {
	t.Parallel()

	server := NewWorkflowConnectServer(nil, WithConnectRouteBusiness(&fakeConnectRouteBusiness{
		listing: &business.ConnectRouteListing{
			Operator:   adapters.ConnectRoutes{{Prefix: "finance.", BaseURL: "http://finance.svc"}},
			Registered: []*models.ConnectRoute{{Prefix: "stawi.v1.", BaseURL: "http://stawi.svc", Owner: "svc"}},
		},
	}))

	resp, err := server.ListConnectRoutes(authedCtx(), &workflowv1.ListConnectRoutesRequest{})
	require.NoError(t, err)
	require.Len(t, resp.GetItems(), 2)
	require.Equal(t, workflowv1.ConnectRouteSource_CONNECT_ROUTE_SOURCE_OPERATOR, resp.GetItems()[0].GetSource())
	require.Empty(t, resp.GetItems()[0].GetOwner())
	require.Equal(t, workflowv1.ConnectRouteSource_CONNECT_ROUTE_SOURCE_REGISTERED, resp.GetItems()[1].GetSource())
	require.Equal(t, "svc", resp.GetItems()[1].GetOwner())
}
