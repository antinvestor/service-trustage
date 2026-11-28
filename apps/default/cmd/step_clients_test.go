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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/pitabwire/frame/v3/config"
	"github.com/stretchr/testify/require"

	appconfig "github.com/antinvestor/service-trustage/apps/default/config"
	"github.com/antinvestor/service-trustage/connector"
	"github.com/antinvestor/service-trustage/connector/adapters"
)

const stepTestToken = "trustage-own-token"

// stepAuthFixture is a trustage process configured like production: OAuth2
// client credentials against an identity provider whose host resolves to a
// private address (as accounts.<zone> does in-cluster) and is not trusted,
// and an echo target on a trusted host.
type stepAuthFixture struct {
	registry  *connector.Registry
	tokenHits *atomic.Int32
	echoURL   string

	mu        sync.Mutex
	echoAuths []string
}

func newStepAuthFixture(t *testing.T, implicit bool) *stepAuthFixture {
	t.Helper()

	f := &stepAuthFixture{tokenHits: &atomic.Int32{}}

	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/oauth2/token" {
			http.NotFound(w, r)
			return
		}
		f.tokenHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": stepTestToken,
			"token_type":   "Bearer",
			"expires_in":   3600,
		})
	}))
	t.Cleanup(idp.Close)
	idpURL, err := url.Parse(idp.URL)
	require.NoError(t, err)

	echo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.echoAuths = append(f.echoAuths, r.Header.Get("Authorization"))
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"echo":true}`))
	}))
	t.Cleanup(echo.Close)
	echoURL, err := url.Parse(echo.URL)
	require.NoError(t, err)
	f.echoURL = "http://localhost:" + echoURL.Port() + "/echo"

	// The echo target is reached by the trusted name "localhost". The
	// identity provider is the private literal 127.0.0.1, which the egress
	// guard refuses to dial.
	t.Setenv("TRUSTAGE_URL_TRUSTED_HOST_SUFFIXES", "localhost")

	cfg := &appconfig.Config{}
	cfg.Oauth2ServiceURI = "http://127.0.0.1:" + idpURL.Port()
	cfg.Oauth2ServiceClientID = "service-trustage"
	cfg.Oauth2ServiceClientSecret = "secret"
	cfg.Oauth2TokenEndpointAuthMethod = "client_secret_post"
	cfg.SetOIDCValue("token_endpoint", "http://127.0.0.1:"+idpURL.Port()+"/oauth2/token")
	cfg.ImplicitServiceAuthTrustedHosts = implicit

	ctx := config.ToContext(context.Background(), cfg)
	clients := newStepHTTPClients(ctx, cfg)
	f.registry = setupConnectorRegistry(clients, cfg, http.DefaultClient, adapters.ConnectRoutes{})
	return f
}

func (f *stepAuthFixture) run(t *testing.T, stepType string, input map[string]any) *connector.ExecutionError {
	t.Helper()
	adapter, err := f.registry.Get(stepType)
	require.NoError(t, err)
	_, execErr := adapter.Execute(context.Background(), &connector.ExecuteRequest{Input: input})
	return execErr
}

func (f *stepAuthFixture) auths() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.echoAuths...)
}

func TestStepClients_StepAuthentication(t *testing.T) {
	tests := []struct {
		name       string
		implicit   bool
		input      func(echoURL string) map[string]any
		wantCode   string
		wantAuth   []string
		wantTokens int32
	}{
		{
			name: "step to an echo target completes without fetching a token",
			input: func(u string) map[string]any {
				return map[string]any{"url": u, "method": http.MethodGet}
			},
			wantAuth: []string{""},
		},
		{
			name: "step auth_header is sent unchanged",
			input: func(u string) map[string]any {
				return map[string]any{"url": u, "method": http.MethodPost, "auth_header": "Bearer step-key"}
			},
			wantAuth: []string{"Bearer step-key"},
		},
		{
			name: "mode service fetches the token outside the egress guard and attaches it",
			input: func(u string) map[string]any {
				return map[string]any{"url": u, "method": http.MethodGet, "auth": map[string]any{"mode": "service"}}
			},
			wantAuth:   []string{"Bearer " + stepTestToken},
			wantTokens: 1,
		},
		{
			name: "mode service is refused for an untrusted host",
			input: func(_ string) map[string]any {
				return map[string]any{
					"url": "https://example.com/hook", "method": http.MethodGet,
					"auth": map[string]any{"mode": "service"},
				}
			},
			wantCode: "SERVICE_AUTH_UNTRUSTED_HOST",
		},
		{
			name:     "compat flag attaches the token to a trusted host",
			implicit: true,
			input: func(u string) map[string]any {
				return map[string]any{"url": u, "method": http.MethodGet}
			},
			wantAuth:   []string{"Bearer " + stepTestToken},
			wantTokens: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newStepAuthFixture(t, tc.implicit)

			execErr := f.run(t, "http.request", tc.input(f.echoURL))

			if tc.wantCode != "" {
				require.NotNil(t, execErr)
				require.Equal(t, tc.wantCode, execErr.Code, execErr.Message)
				require.Empty(t, f.auths())
			} else {
				require.Nil(t, execErr, "step must complete")
				require.Equal(t, tc.wantAuth, f.auths())
			}
			require.Equal(t, tc.wantTokens, f.tokenHits.Load(), "token endpoint hits")
		})
	}
}

func TestStepClients_WebhookStepCarriesNoToken(t *testing.T) {
	f := newStepAuthFixture(t, false)

	execErr := f.run(t, "webhook.call", map[string]any{"url": f.echoURL, "body": map[string]any{"a": 1}})

	require.Nil(t, execErr, "webhook step must complete")
	require.Equal(t, []string{""}, f.auths())
	require.Zero(t, f.tokenHits.Load())
}
