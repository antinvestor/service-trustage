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

//nolint:testpackage // shares the loader tests' mock client.
package workflows

import (
	"context"
	"testing"
	"testing/fstest"

	"connectrpc.com/connect/v2"
	"github.com/stretchr/testify/require"

	workflowv1 "github.com/antinvestor/service-trustage/gen/go/workflow/v1"
	"github.com/antinvestor/service-trustage/gen/go/workflow/v1/workflowv1connect"
)

// The generated Connect client must keep satisfying the setup seam.
var _ SetupClient = (workflowv1connect.WorkflowServiceClient)(nil)

// mockSetupClient records the order of route registrations and workflow
// creations.
type mockSetupClient struct {
	mockWorkflowClient

	calls       []string
	registered  []*workflowv1.RegisterConnectRouteRequest
	registerErr error
}

func (m *mockSetupClient) RegisterConnectRoute(
	_ context.Context,
	req *workflowv1.RegisterConnectRouteRequest,
) (*workflowv1.RegisterConnectRouteResponse, error) {
	m.calls = append(m.calls, "route:"+req.GetPrefix())
	if m.registerErr != nil {
		return nil, m.registerErr
	}
	m.registered = append(m.registered, req)
	return &workflowv1.RegisterConnectRouteResponse{Route: &workflowv1.ConnectRoute{
		Prefix: req.GetPrefix(), BaseUrl: req.GetBaseUrl(), Owner: "svc",
	}}, nil
}

func (m *mockSetupClient) CreateWorkflow(
	ctx context.Context,
	req *workflowv1.CreateWorkflowRequest,
) (*workflowv1.CreateWorkflowResponse, error) {
	m.calls = append(m.calls, "workflow:"+req.GetDsl().GetFields()["name"].GetStringValue())
	return m.mockWorkflowClient.CreateWorkflow(ctx, req)
}

func TestRegisterRoute_SendsPrefixAndBaseURL(t *testing.T) {
	client := &mockSetupClient{}

	require.NoError(t, RegisterRoute(context.Background(), client, "stawi.v1.", "http://stawi.svc:80"))
	require.Len(t, client.registered, 1)
	require.Equal(t, "stawi.v1.", client.registered[0].GetPrefix())
	require.Equal(t, "http://stawi.svc:80", client.registered[0].GetBaseUrl())
}

func TestRegisterRoute_RequiresBothFields(t *testing.T) {
	client := &mockSetupClient{}

	require.Error(t, RegisterRoute(context.Background(), client, "", "http://stawi.svc"))
	require.Error(t, RegisterRoute(context.Background(), client, "stawi.v1.", ""))
	require.Empty(t, client.calls)
}

func TestRegisterRoute_SurfacesRefusal(t *testing.T) {
	client := &mockSetupClient{
		registerErr: connect.NewError(connect.CodePermissionDenied, "owned by another service"),
	}

	err := RegisterRoute(context.Background(), client, "stawi.v1.", "http://stawi.svc")
	require.Error(t, err)
	require.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
	require.Contains(t, err.Error(), "stawi.v1.")
}

func TestSyncFromFSWithRoutes_RegistersRoutesBeforeWorkflows(t *testing.T) {
	client := &mockSetupClient{}
	fsys := fstest.MapFS{
		"a.json": {Data: []byte(dslDoc("alpha"))},
	}

	err := SyncFromFSWithRoutes(context.Background(), client, fsys,
		Route{Prefix: "stawi.v1.", BaseURL: "http://stawi.svc"},
		Route{Prefix: "loans.v1.", BaseURL: "http://loans.svc"},
	)
	require.NoError(t, err)
	require.Equal(t, []string{"route:stawi.v1.", "route:loans.v1.", "workflow:alpha"}, client.calls)
	require.Equal(t, []string{"id-alpha"}, client.activated)
}

func TestSyncFromFSWithRoutes_StopsWhenARouteIsRefused(t *testing.T) {
	client := &mockSetupClient{registerErr: connect.NewError(connect.CodeFailedPrecondition, "operator route")}
	fsys := fstest.MapFS{"a.json": {Data: []byte(dslDoc("alpha"))}}

	err := SyncFromFSWithRoutes(context.Background(), client, fsys,
		Route{Prefix: "stawi.v1.", BaseURL: "http://stawi.svc"})
	require.Error(t, err)
	require.Equal(t, []string{"route:stawi.v1."}, client.calls, "no workflow is synced after a refused route")
}
