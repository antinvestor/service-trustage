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

package workflows

import (
	"context"
	"errors"
	"fmt"
	"io/fs"

	"github.com/pitabwire/util"

	workflowv1 "github.com/antinvestor/service-trustage/gen/go/workflow/v1"
)

// RouteClient is the subset of workflowv1connect.WorkflowServiceClient
// RegisterRoute needs; that client satisfies it.
type RouteClient interface {
	RegisterConnectRoute(
		context.Context, *workflowv1.RegisterConnectRouteRequest,
	) (*workflowv1.RegisterConnectRouteResponse, error)
}

// SetupClient is what SyncFromFSWithRoutes needs; the generated
// workflowv1connect.WorkflowServiceClient satisfies it.
type SetupClient interface {
	WorkflowClient
	RouteClient
}

// Route tells Trustage where connect.call steps reach a service: every
// fully-qualified service name starting with Prefix (a proto package
// prefix ending in ".", e.g. "stawi.v1.") is called at BaseURL (a bare
// http(s) origin on Trustage's host allowlist, e.g. "http://stawi.svc:80").
type Route struct {
	Prefix  string
	BaseURL string
}

// RegisterRoute registers the calling service's connect.call route with
// Trustage. Call it from the service's setup Job with the service's own
// (internal) service account. It is idempotent for the owner — re-running
// it keeps or updates the base URL — and fails if another service owns the
// prefix or an overlapping one, if the host is not allowlisted, or if it
// conflicts with an operator route in TRUSTAGE_CONNECT_ROUTES.
func RegisterRoute(ctx context.Context, client RouteClient, prefix, baseURL string) error {
	if prefix == "" || baseURL == "" {
		return errors.New("workflows: route prefix and base url are required")
	}

	resp, err := client.RegisterConnectRoute(ctx, &workflowv1.RegisterConnectRouteRequest{
		Prefix:  prefix,
		BaseUrl: baseURL,
	})
	if err != nil {
		return fmt.Errorf("workflows: register connect route %s: %w", prefix, err)
	}

	util.Log(ctx).
		WithField("prefix", resp.GetRoute().GetPrefix()).
		WithField("base_url", resp.GetRoute().GetBaseUrl()).
		Info("workflows: connect route registered")

	return nil
}

// SyncFromFSWithRoutes registers routes and then syncs the workflow
// documents in fsys (see SyncFromFS). Routes go first so a workflow that
// starts as soon as it is activated can already reach its services.
func SyncFromFSWithRoutes(ctx context.Context, client SetupClient, fsys fs.FS, routes ...Route) error {
	for _, route := range routes {
		if err := RegisterRoute(ctx, client, route.Prefix, route.BaseURL); err != nil {
			return err
		}
	}

	return SyncFromFS(ctx, client, fsys)
}
