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

package main

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	frameclient "github.com/pitabwire/frame/v3/client"
	oauth2source "github.com/pitabwire/frame/v3/client/oauth2"
	"github.com/pitabwire/util"
	"golang.org/x/oauth2"

	appconfig "github.com/antinvestor/service-trustage/apps/default/config"
	"github.com/antinvestor/service-trustage/connector/adapters"
)

// stepHTTPClients are the clients for workflow steps that call
// workflow-supplied URLs.
type stepHTTPClients struct {
	// egress carries no platform credentials.
	egress *http.Client
	// service attaches trustage's service token, for steps that declare
	// auth mode "service". Nil when service auth is not configured.
	service *http.Client
}

// newStepHTTPClients builds both step clients over the SSRF egress guard.
//
// Neither is wrapped in Frame's outbound OAuth: that would fetch trustage's
// token through the guard (the identity provider resolves to a private
// in-cluster address, so every step failed) and then attach it to every
// workflow-supplied URL. The service token is fetched with a plain no-auth
// platform client instead, and attached only to trusted hosts.
func newStepHTTPClients(ctx context.Context, cfg *appconfig.Config) stepHTTPClients {
	clients := stepHTTPClients{
		egress: frameclient.NewHTTPClient(ctx,
			frameclient.WithHTTPNoAuth(),
			frameclient.WithHTTPTransport(adapters.EgressTransport()),
			frameclient.WithHTTPCheckRedirect(adapters.EgressCheckRedirect),
		),
	}

	source, err := serviceTokenSource(ctx, cfg)
	if err != nil {
		util.Log(ctx).WithError(err).Warn("service token source unavailable; steps with auth mode service will fail")
		return clients
	}
	if source == nil {
		return clients
	}

	clients.service = frameclient.NewHTTPClient(ctx,
		frameclient.WithHTTPNoAuth(),
		frameclient.WithHTTPTransport(adapters.NewServiceAuthTransport(adapters.EgressTransport(), source)),
		frameclient.WithHTTPCheckRedirect(adapters.ServiceAuthCheckRedirect),
	)
	return clients
}

// serviceTokenSource returns trustage's client-credentials token source, or
// nil when OAuth2 is not configured. Token requests go through a no-auth
// platform client, not the egress guard.
//
//nolint:nilnil // nil source with nil error means "not configured"
func serviceTokenSource(ctx context.Context, cfg *appconfig.Config) (oauth2.TokenSource, error) {
	if strings.TrimSpace(cfg.GetOauth2TokenEndpointAuthMethod()) == "" {
		return nil, nil
	}

	tokenClient := frameclient.NewHTTPClient(ctx, frameclient.WithHTTPNoAuth())
	source, err := oauth2source.NewTokenSource(ctx, tokenClient, cfg)
	if err != nil {
		return nil, fmt.Errorf("build service token source: %w", err)
	}
	return source, nil
}

func (c stepHTTPClients) authOptions(cfg *appconfig.Config) []adapters.StepAuthOption {
	opts := []adapters.StepAuthOption{
		adapters.WithImplicitServiceAuthForTrustedHosts(cfg.ImplicitServiceAuthTrustedHosts),
	}
	if c.service != nil {
		opts = append(opts, adapters.WithServiceAuthClient(c.service))
	}
	return opts
}
