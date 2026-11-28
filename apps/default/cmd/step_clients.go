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
	"time"

	frameclient "github.com/pitabwire/frame/v3/client"
	oauth2source "github.com/pitabwire/frame/v3/client/oauth2"
	"github.com/pitabwire/util"
	"golang.org/x/oauth2"

	appconfig "github.com/antinvestor/service-trustage/apps/default/config"
	"github.com/antinvestor/service-trustage/connector/adapters"
)

// serviceTokenTimeout bounds one token request to the identity provider.
// Steps also stop waiting when their own context ends.
const serviceTokenTimeout = 10 * time.Second

// stepHTTPClients are the outbound clients for workflow steps.
type stepHTTPClients struct {
	// egress carries no platform credentials.
	egress *http.Client
	// service attaches trustage's service token, for steps that declare
	// auth mode "service". Nil when service auth is not configured.
	service *http.Client
	// connect is the connect.call client. It attaches the service token
	// only to trusted hosts and operator routes, on every hop.
	connect *http.Client
	// hosts is TRUSTAGE_SERVICE_AUTH_HOSTS.
	hosts adapters.ServiceAuthHosts
}

// newStepHTTPClients builds the step clients.
//
// None is wrapped in Frame's outbound OAuth. That transport fetched
// trustage's token through the egress guard (the identity provider resolves
// to a private in-cluster address, so every step failed), attached it to
// every workflow-supplied URL, and re-added it on every redirect hop. The
// token is fetched with a plain no-auth platform client instead, and
// attached per hop only to hosts allowed to receive it.
func newStepHTTPClients(
	ctx context.Context,
	cfg *appconfig.Config,
	routes adapters.ConnectRoutes,
) (stepHTTPClients, error) {
	hosts, err := adapters.ParseServiceAuthHosts(cfg.ServiceAuthHosts)
	if err != nil {
		return stepHTTPClients{}, err
	}

	clients := stepHTTPClients{
		hosts: hosts,
		egress: frameclient.NewHTTPClient(ctx,
			frameclient.WithHTTPNoAuth(),
			frameclient.WithHTTPTransport(adapters.EgressTransport()),
			frameclient.WithHTTPCheckRedirect(adapters.EgressCheckRedirect),
		),
	}

	source, err := serviceTokenSource(ctx, cfg)
	if err != nil {
		util.Log(ctx).WithError(err).Warn("service token source unavailable; service-authenticated calls will fail")
	}

	// connect.call keeps the platform's plain transport: operator routes may
	// legitimately name private addresses the egress guard would refuse.
	connectBase := http.DefaultTransport
	if t, ok := http.DefaultTransport.(*http.Transport); ok {
		connectBase = t.Clone()
	}
	clients.connect = frameclient.NewHTTPClient(ctx,
		frameclient.WithHTTPNoAuth(),
		frameclient.WithHTTPTransport(adapters.NewServiceAuthTransport(connectBase, source, routes.AllowsServiceToken)),
		frameclient.WithHTTPCheckRedirect(adapters.ServiceAuthRedirectPolicy(routes.AllowsServiceToken)),
	)

	if source != nil {
		clients.service = frameclient.NewHTTPClient(ctx,
			frameclient.WithHTTPNoAuth(),
			frameclient.WithHTTPTransport(adapters.NewServiceAuthTransport(
				adapters.EgressTransport(), source, hosts.Allows)),
			frameclient.WithHTTPCheckRedirect(adapters.ServiceAuthRedirectPolicy(hosts.Allows)),
		)
	}
	return clients, nil
}

// serviceTokenSource returns trustage's client-credentials token source, or
// nil when OAuth2 is not configured. Token requests go through a no-auth
// platform client with a short timeout, not the egress guard.
//
//nolint:nilnil // nil source with nil error means "not configured"
func serviceTokenSource(ctx context.Context, cfg *appconfig.Config) (oauth2.TokenSource, error) {
	if strings.TrimSpace(cfg.GetOauth2TokenEndpointAuthMethod()) == "" {
		return nil, nil
	}

	tokenClient := frameclient.NewHTTPClient(ctx,
		frameclient.WithHTTPNoAuth(),
		frameclient.WithHTTPTimeout(serviceTokenTimeout),
	)
	source, err := oauth2source.NewTokenSource(ctx, tokenClient, cfg)
	if err != nil {
		return nil, fmt.Errorf("build service token source: %w", err)
	}
	return source, nil
}

func (c stepHTTPClients) authOptions(cfg *appconfig.Config) []adapters.StepAuthOption {
	opts := []adapters.StepAuthOption{
		adapters.WithImplicitServiceAuthForTrustedHosts(cfg.ImplicitServiceAuthTrustedHosts),
		adapters.WithServiceAuthHosts(c.hosts),
	}
	if c.service != nil {
		opts = append(opts, adapters.WithServiceAuthClient(c.service))
	}
	return opts
}
