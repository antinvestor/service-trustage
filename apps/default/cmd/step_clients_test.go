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
	"strings"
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
	echoPort  string

	mu        sync.Mutex
	echoAuths []string
}

func newStepAuthFixture(t *testing.T, implicit bool, allowlist string) *stepAuthFixture {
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
	f.echoPort = echoURL.Port()
	f.echoURL = "http://echo.localhost:" + f.echoPort + "/echo"

	// The echo target is reached by the trusted name "echo.localhost"
	// (*.localhost resolves to loopback). The identity provider is the
	// private literal 127.0.0.1, which the egress guard refuses to dial.
	t.Setenv("TRUSTAGE_URL_TRUSTED_HOST_SUFFIXES", "localhost")

	cfg := &appconfig.Config{}
	cfg.Oauth2ServiceURI = "http://127.0.0.1:" + idpURL.Port()
	cfg.Oauth2ServiceClientID = "service-trustage"
	cfg.Oauth2ServiceClientSecret = "secret"
	cfg.Oauth2TokenEndpointAuthMethod = "client_secret_post"
	cfg.SetOIDCValue("token_endpoint", "http://127.0.0.1:"+idpURL.Port()+"/oauth2/token")
	cfg.ImplicitServiceAuthTrustedHosts = implicit
	cfg.ServiceAuthHosts = strings.ReplaceAll(allowlist, "ECHO", "echo.localhost:"+f.echoPort)

	ctx := config.ToContext(context.Background(), cfg)
	clients, err := newStepHTTPClients(ctx, cfg, adapters.ConnectRoutes{})
	require.NoError(t, err)
	f.registry = setupConnectorRegistry(clients, cfg, adapters.ConnectRoutes{})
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
		allowlist  string // TRUSTAGE_SERVICE_AUTH_HOSTS; ECHO is the echo host:port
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
			name:      "mode service fetches the token outside the egress guard and attaches it",
			allowlist: "ECHO",
			input: func(u string) map[string]any {
				return map[string]any{"url": u, "method": http.MethodGet, "auth": map[string]any{"mode": "service"}}
			},
			wantAuth:   []string{"Bearer " + stepTestToken},
			wantTokens: 1,
		},
		{
			name:      "mode service is refused for a host off the allowlist",
			allowlist: "ECHO",
			input: func(_ string) map[string]any {
				return map[string]any{
					"url": "https://example.com/hook", "method": http.MethodGet,
					"auth": map[string]any{"mode": "service"},
				}
			},
			wantCode: "SERVICE_AUTH_HOST_NOT_ALLOWED",
		},
		{
			name: "mode service is refused for a trusted host when the allowlist is empty",
			input: func(u string) map[string]any {
				return map[string]any{"url": u, "method": http.MethodGet, "auth": map[string]any{"mode": "service"}}
			},
			wantCode: "SERVICE_AUTH_HOST_NOT_ALLOWED",
		},
		{
			name:      "compat flag attaches the token to an allowlisted host",
			implicit:  true,
			allowlist: "ECHO",
			input: func(u string) map[string]any {
				return map[string]any{"url": u, "method": http.MethodGet}
			},
			wantAuth:   []string{"Bearer " + stepTestToken},
			wantTokens: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newStepAuthFixture(t, tc.implicit, tc.allowlist)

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
	f := newStepAuthFixture(t, false, "ECHO")

	execErr := f.run(t, "webhook.call", map[string]any{"url": f.echoURL, "body": map[string]any{"a": 1}})

	require.Nil(t, execErr, "webhook step must complete")
	require.Equal(t, []string{""}, f.auths())
	require.Zero(t, f.tokenHits.Load())
}

// connect.call carries the service token to an allowlisted endpoint, but a
// redirect from there to any other host is refused and never contacted.
func TestStepClients_ConnectCallTokenNeverFollowsRedirectOffTrustedHosts(t *testing.T) {
	var externalHits atomic.Int32
	external := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		externalHits.Add(1)
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(external.Close)
	externalURL, err := url.Parse(external.URL)
	require.NoError(t, err)

	var mu sync.Mutex
	var seen []string
	svcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Get("Authorization"))
		mu.Unlock()
		if strings.HasPrefix(r.URL.Path, "/redirect/") {
			// 127.0.0.1 is neither trusted nor a route.
			http.Redirect(w, r, "http://127.0.0.1:"+externalURL.Port()+"/collect", http.StatusTemporaryRedirect)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(svcSrv.Close)
	svcURL, err := url.Parse(svcSrv.URL)
	require.NoError(t, err)

	f := newStepAuthFixture(t, false, "rpc.localhost:"+svcURL.Port())
	call := func(endpoint string) *connector.ExecutionError {
		return f.run(t, "connect.call", map[string]any{
			"service":  "loans.v1.LoanService",
			"rpc":      "Run",
			"request":  map[string]any{},
			"endpoint": endpoint,
		})
	}

	require.Nil(t, call("http://rpc.localhost:"+svcURL.Port()))
	execErr := call("http://rpc.localhost:" + svcURL.Port() + "/redirect")
	require.NotNil(t, execErr)
	require.Equal(t, "CONNECT_REDIRECT_REFUSED", execErr.Code, execErr.Message)

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []string{"Bearer " + stepTestToken, "Bearer " + stepTestToken}, seen,
		"the trusted endpoint gets the token on each call")
	require.Zero(t, externalHits.Load(), "the redirect target must never be contacted")
}

// A workflow-supplied connect.call endpoint on a trusted host that is not
// in TRUSTAGE_SERVICE_AUTH_HOSTS or a route gets no token.
func TestStepClients_ConnectCallEndpointOffAllowlistGetsNoToken(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	srvURL, err := url.Parse(srv.URL)
	require.NoError(t, err)

	f := newStepAuthFixture(t, false, "billing.localhost")
	execErr := f.run(t, "connect.call", map[string]any{
		"service": "evil.v1.Steal", "rpc": "Grab", "endpoint": "http://attacker-pod.localhost:" + srvURL.Port(),
	})
	require.Nil(t, execErr)

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []string{""}, seen)
	require.Zero(t, f.tokenHits.Load(), "no token is even fetched")
}

func TestConnectRouteTransport_NoEnvironmentProxy(t *testing.T) {
	require.Nil(t, connectRouteTransport().Proxy)
}
