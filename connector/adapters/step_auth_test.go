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

//nolint:testpackage // package-local: drives adapters through the scripted egress guard.
package adapters

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"

	"github.com/antinvestor/service-trustage/connector"
)

const testServiceToken = "trustage-service-token"

// countingTokenSource hands out a fixed token and counts fetches.
type countingTokenSource struct {
	calls atomic.Int32
	err   error
}

func (c *countingTokenSource) Token() (*oauth2.Token, error) {
	c.calls.Add(1)
	if c.err != nil {
		return nil, c.err
	}
	return &oauth2.Token{AccessToken: testServiceToken, TokenType: "Bearer"}, nil
}

// recordingServer records the Authorization header of every request.
type recordingServer struct {
	*httptest.Server

	mu    sync.Mutex
	auths []string
}

func newRecordingServer(t *testing.T, handler http.HandlerFunc) *recordingServer {
	t.Helper()
	rs := &recordingServer{}
	rs.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rs.mu.Lock()
		rs.auths = append(rs.auths, r.Header.Get("Authorization"))
		rs.mu.Unlock()
		if handler != nil {
			handler(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(rs.Close)
	return rs
}

func (rs *recordingServer) authHeaders() []string {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return append([]string(nil), rs.auths...)
}

// stepClients returns a no-auth egress client and a service-token client
// over the same scripted guard, the way main.go builds them.
func stepClients(g *egressGuard, ts oauth2.TokenSource) (*http.Client, *http.Client) {
	egress := guardedClient(g)
	service := &http.Client{
		Transport:     NewServiceAuthTransport(g.transport(), ts),
		CheckRedirect: g.serviceAuthCheckRedirect,
	}
	return egress, service
}

type stepAdapterCase struct {
	name    string
	adapter func(egress *http.Client, opts ...StepAuthOption) connector.Adapter
	method  string
}

func stepAdapterCases() []stepAdapterCase {
	return []stepAdapterCase{
		{
			name: httpType,
			adapter: func(c *http.Client, opts ...StepAuthOption) connector.Adapter {
				return NewHTTPAdapter(c, opts...)
			},
			method: http.MethodGet,
		},
		{
			name: webhookType,
			adapter: func(c *http.Client, opts ...StepAuthOption) connector.Adapter {
				return NewWebhookAdapter(c, opts...)
			},
			method: http.MethodPost,
		},
	}
}

func stepInput(rawURL, method string, extra map[string]any) map[string]any {
	in := map[string]any{"url": rawURL, "method": method}
	for k, v := range extra {
		in[k] = v
	}
	return in
}

func TestStepAuth_ModesAndTrust(t *testing.T) {
	t.Parallel()

	type outcome struct {
		code       string // expected ExecutionError code, "" for success
		wantAuth   string // Authorization the target must see
		wantTokens int32
		wantHits   int
	}

	tests := []struct {
		name     string
		host     string // "trusted" (.svc) or "public"
		extra    map[string]any
		implicit bool
		noClient bool
		want     outcome
	}{
		{
			name: "default mode sends no platform token to a trusted host",
			host: "trusted",
			want: outcome{wantAuth: "", wantHits: 1},
		},
		{
			name: "default mode sends no platform token to a public host",
			host: "public",
			want: outcome{wantAuth: "", wantHits: 1},
		},
		{
			name:  "auth_header is sent unchanged",
			host:  "public",
			extra: map[string]any{"auth_header": "Bearer step-own-key"},
			want:  outcome{wantAuth: "Bearer step-own-key", wantHits: 1},
		},
		{
			name:  "Authorization in headers is sent unchanged",
			host:  "trusted",
			extra: map[string]any{"headers": map[string]any{"Authorization": "Basic c3RlcDprZXk="}},
			want:  outcome{wantAuth: "Basic c3RlcDprZXk=", wantHits: 1},
		},
		{
			name:  "explicit mode none behaves like the default",
			host:  "trusted",
			extra: map[string]any{"auth": map[string]any{"mode": "none"}},
			want:  outcome{wantAuth: "", wantHits: 1},
		},
		{
			name:  "mode service attaches the token for a trusted host",
			host:  "trusted",
			extra: map[string]any{"auth": map[string]any{"mode": "service"}},
			want:  outcome{wantAuth: "Bearer " + testServiceToken, wantTokens: 1, wantHits: 1},
		},
		{
			name:  "mode service is refused for an untrusted host",
			host:  "public",
			extra: map[string]any{"auth": map[string]any{"mode": "service"}},
			want:  outcome{code: "SERVICE_AUTH_UNTRUSTED_HOST"},
		},
		{
			name: "mode service cannot be combined with a step Authorization",
			host: "trusted",
			extra: map[string]any{
				"auth":    map[string]any{"mode": "service"},
				"headers": map[string]any{"authorization": "Bearer mine"},
			},
			want: outcome{code: "INVALID_AUTH"},
		},
		{
			name:     "mode service without a configured service client fails",
			host:     "trusted",
			extra:    map[string]any{"auth": map[string]any{"mode": "service"}},
			noClient: true,
			want:     outcome{code: "SERVICE_AUTH_UNAVAILABLE"},
		},
		{
			name:  "unknown mode is rejected",
			host:  "trusted",
			extra: map[string]any{"auth": map[string]any{"mode": "workload"}},
			want:  outcome{code: "INVALID_AUTH_MODE"},
		},
		{
			name:  "auth that is not an object is rejected",
			host:  "trusted",
			extra: map[string]any{"auth": "service"},
			want:  outcome{code: "INVALID_AUTH_MODE"},
		},
		{
			name:     "compat flag attaches the token to a trusted host without auth",
			host:     "trusted",
			implicit: true,
			want:     outcome{wantAuth: "Bearer " + testServiceToken, wantTokens: 1, wantHits: 1},
		},
		{
			name:     "compat flag never attaches the token to an untrusted host",
			host:     "public",
			implicit: true,
			want:     outcome{wantAuth: "", wantHits: 1},
		},
		{
			name:     "compat flag leaves a step Authorization alone",
			host:     "trusted",
			implicit: true,
			extra:    map[string]any{"headers": map[string]any{"Authorization": "Bearer mine"}},
			want:     outcome{wantAuth: "Bearer mine", wantHits: 1},
		},
		{
			name:     "compat flag does not override explicit mode none",
			host:     "trusted",
			implicit: true,
			extra:    map[string]any{"auth": map[string]any{"mode": "none"}},
			want:     outcome{wantAuth: "", wantHits: 1},
		},
	}

	for _, ac := range stepAdapterCases() {
		for _, tc := range tests {
			t.Run(ac.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()

				target := newRecordingServer(t, nil)
				port := serverPort(t, target.Server)
				// public.example stands in for an internet host: the scripted
				// resolver answers loopback and loopbackIsPublic lets it pass.
				urls := map[string]string{
					"trusted": "http://api.platform.svc:" + port + "/hook",
					"public":  "http://public.example:" + port + "/hook",
				}
				g := newEgressGuard(newFakeResolver(map[string][][]string{
					"api.platform.svc": {{"127.0.0.1"}},
					"public.example":   {{"127.0.0.1"}},
				}), loopbackIsPublic)
				ts := &countingTokenSource{}
				egress, service := stepClients(g, ts)

				opts := []StepAuthOption{
					WithImplicitServiceAuthForTrustedHosts(tc.implicit),
					withEgressGuard(g),
				}
				if !tc.noClient {
					opts = append(opts, WithServiceAuthClient(service))
				}
				adapter := ac.adapter(egress, opts...)

				_, execErr := adapter.Execute(context.Background(), &connector.ExecuteRequest{
					Input: stepInput(urls[tc.host], ac.method, tc.extra),
				})

				if tc.want.code != "" {
					require.NotNil(t, execErr)
					require.Equal(t, tc.want.code, execErr.Code, execErr.Message)
					require.Equal(t, connector.ErrorFatal, execErr.Class)
					require.Empty(t, target.authHeaders(), "a refused step must not reach the target")
					require.Zero(t, ts.calls.Load(), "a refused step must not fetch a token")
					return
				}

				require.Nil(t, execErr)
				require.Equal(t, []string{tc.want.wantAuth}, target.authHeaders())
				require.Equal(t, tc.want.wantTokens, ts.calls.Load())
			})
		}
	}
}

// trustTestGuard resolves the trusted and public test hosts to loopback.
func trustTestGuard() *egressGuard {
	return newEgressGuard(newFakeResolver(map[string][][]string{
		"api.platform.svc":   {{"127.0.0.1"}},
		"other.platform.svc": {{"127.0.0.1"}},
		"public.example":     {{"127.0.0.1"}},
	}), loopbackIsPublic)
}

func doGet(t *testing.T, client *http.Client, rawURL, presetAuth string) error {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, rawURL, nil)
	require.NoError(t, err)
	if presetAuth != "" {
		req.Header.Set("Authorization", presetAuth)
	}
	resp, err := client.Do(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	return err
}

func TestServiceAuthTransport_TokenOnlyForTrustedHosts(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		host     string
		preset   string
		wantAuth string
	}{
		{name: "trusted host gets the token", host: "api.platform.svc", wantAuth: "Bearer " + testServiceToken},
		{name: "untrusted host gets nothing", host: "public.example"},
		{name: "untrusted host loses a preset Authorization", host: "public.example", preset: "Bearer x"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			target := newRecordingServer(t, nil)
			g := trustTestGuard()
			client := &http.Client{Transport: NewServiceAuthTransport(g.transport(), &countingTokenSource{})}

			require.NoError(t, doGet(t, client, "http://"+tc.host+":"+serverPort(t, target.Server), tc.preset))
			require.Equal(t, []string{tc.wantAuth}, target.authHeaders())
		})
	}
}

func TestServiceAuthClient_RedirectOffTrustedSetDropsToken(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// permissive uses the service transport with net/http's default
		// redirect policy instead of ServiceAuthCheckRedirect.
		permissive bool
		toTrusted  bool
		wantErr    error
		wantFinal  []string // Authorization seen by the redirect target
	}{
		{
			name:    "redirect to an untrusted host is refused and never reached",
			wantErr: errServiceAuthRedirect,
		},
		{
			name:      "redirect within the trusted set keeps the token",
			toTrusted: true,
			wantFinal: []string{"Bearer " + testServiceToken},
		},
		{
			name:       "a permissive redirect policy still drops the token off the trusted set",
			permissive: true,
			wantFinal:  []string{""},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			final := newRecordingServer(t, nil)
			finalHost := "public.example"
			if tc.toTrusted {
				finalHost = "other.platform.svc"
			}
			finalURL := "http://" + finalHost + ":" + serverPort(t, final.Server) + "/collect"
			redirector := newRecordingServer(t, func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, finalURL, http.StatusFound)
			})

			g := trustTestGuard()
			ts := &countingTokenSource{}
			_, client := stepClients(g, ts)
			if tc.permissive {
				client = &http.Client{Transport: NewServiceAuthTransport(g.transport(), ts)}
			}

			err := doGet(t, client, "http://api.platform.svc:"+serverPort(t, redirector.Server)+"/start", "")

			require.Equal(t, []string{"Bearer " + testServiceToken}, redirector.authHeaders(),
				"the trusted first hop carries the token")
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				require.Empty(t, final.authHeaders(), "the off-trusted host must not be contacted")
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantFinal, final.authHeaders())
		})
	}
}

func TestServiceAuthTransport_TokenErrorFailsRequest(t *testing.T) {
	t.Parallel()

	target := newRecordingServer(t, nil)
	client := &http.Client{Transport: NewServiceAuthTransport(trustTestGuard().transport(),
		&countingTokenSource{err: errors.New("idp down")})}

	err := doGet(t, client, "http://api.platform.svc:"+serverPort(t, target.Server), "")
	require.ErrorContains(t, err, "idp down")
	require.Empty(t, target.authHeaders(), "no unauthenticated fallback request")
}
