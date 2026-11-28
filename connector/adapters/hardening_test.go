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

//nolint:testpackage // package-local: exercises unexported host and address policy.
package adapters

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"

	"github.com/antinvestor/service-trustage/connector"
)

func TestIsTrustedHostname_RejectsMalformedAndIPShapedNames(t *testing.T) {
	t.Parallel()

	tests := []struct {
		host string
		want bool
	}{
		{"foo.svc", true},
		{"FOO.SVC", true},
		{"foo.svc.", true},
		{"xn--80ak6aa92e.svc", true},
		{"my_svc.ns.svc", true},
		{"svc", false},
		{".svc", false},
		{"svc.cluster.local", false},
		{"a..svc", false},
		{"foo.svc..", false},
		{"a b.svc", false},
		{"a/b.svc", false},
		{"a.svc:80", false},
		{"[::1].svc", false},
		{"::ffff:169.254.169.254%.svc", false},
		{"::ffff:7f00:1.svc", false},
		{"127.0.0.1.svc", false},
		{"127.0.0.1.svc.cluster.local", false},
		{"169.254.169.254.svc", false},
		{"2130706433.svc", false},
		{"0x7f.0.0.1.svc", false},
		{"017700000001.svc", false},
		{"0x7f000001.svc", false},
		{"127.1.svc", false},
		{"10.svc", false},
	}
	for _, tc := range tests {
		t.Run(tc.host, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, isTrustedHostname(tc.host))
		})
	}
}

func TestIsTrustedURLHost_URLTricks(t *testing.T) {
	t.Parallel()

	tests := []struct {
		raw  string
		want bool
	}{
		{"http://a.svc@1.2.3.4/", false},
		{"http://1.2.3.4#@a.svc/", false},
		{"http://foo%2esvc/", false},
		{"http://FOO.SVC:443/", true},
		{"http://foo.svc.:80/", true},
	}
	for _, tc := range tests {
		u, err := url.Parse(tc.raw)
		if err != nil {
			continue // unparseable URLs never reach a client
		}
		require.Equal(t, tc.want, isTrustedURLHost(u), tc.raw)
	}
}

func TestIsPrivateIP_TranslationAndTunnelRanges(t *testing.T) {
	t.Parallel()

	tests := []struct {
		ip   string
		want bool
	}{
		{"64:ff9b::a9fe:a9fe", true},  // NAT64 of 169.254.169.254
		{"64:ff9b::a00:1", true},      // NAT64 of 10.0.0.1
		{"64:ff9b::808:808", false},   // NAT64 of 8.8.8.8
		{"64:ff9b:1::a00:1", true},    // local-use NAT64
		{"2002:a9fe:a9fe::1", true},   // 6to4 of 169.254.169.254
		{"2002:7f00:1::1", true},      // 6to4 of 127.0.0.1
		{"2002:808:808::1", false},    // 6to4 of 8.8.8.8
		{"2001:0:4136:e378::1", true}, // Teredo
		{"::a9fe:a9fe", true},         // IPv4-compatible 169.254.169.254
		{"::808:808", true},           // IPv4-compatible (deprecated range)
		{"::ffff:169.254.169.254", true},
		{"2606:4700:4700::1111", false},
		{"8.8.8.8", false},
	}
	for _, tc := range tests {
		t.Run(tc.ip, func(t *testing.T) {
			t.Parallel()
			ip := net.ParseIP(tc.ip)
			require.NotNil(t, ip)
			require.Equal(t, tc.want, isPrivateIP(ip))
		})
	}
}

func TestParseServiceAuthHosts_RejectsMalformedEntries(t *testing.T) {
	t.Parallel()

	for _, bad := range []string{
		"a.svc:", "a.svc:99999", "a.svc:65536", "a.svc:0", "0x7f.0.0.1", "2130706433", "127.1",
		"a.123", "a b.svc", "a_b..svc", "1.2.3.4", "::1", "*.svc",
	} {
		_, err := ParseServiceAuthHosts(bad)
		require.Error(t, err, bad)
	}
	for _, good := range []string{"a.svc:65535", "a.svc:1", "billing-2.platform.svc", "api.example.com:443"} {
		_, err := ParseServiceAuthHosts(good)
		require.NoError(t, err, good)
	}
}

// Entries are scheme-agnostic: "host" matches http and https on any port,
// "host:port" matches that port under either scheme.
func TestServiceAuthHosts_SchemeHandling(t *testing.T) {
	t.Parallel()

	hosts := mustHosts(t, "billing.platform.svc, x.svc:443")
	for raw, want := range map[string]bool{
		"http://billing.platform.svc/":  true,
		"https://billing.platform.svc/": true,
		"https://x.svc/":                true,
		"http://x.svc:443/":             true,
		"http://x.svc/":                 false,
		"http://billing.platform.svc:/": true,
	} {
		u, err := url.Parse(raw)
		require.NoError(t, err)
		require.Equal(t, want, hosts.Allows(u), raw)
	}
}

// tokenRecorder serves connect replies and records Authorization headers.
type tokenRecorder struct {
	mu    sync.Mutex
	auths []string
}

func (r *tokenRecorder) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		r.auths = append(r.auths, req.Header.Get("Authorization"))
		r.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (r *tokenRecorder) got() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.auths...)
}

// connectTokenClient sends every dial to srv and attaches the token where
// allow says, as main.go wires connect.call.
func connectTokenClient(srv *httptest.Server, allow HostAllowFunc) *http.Client {
	addr := srv.Listener.Addr().String()
	base := &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}}
	src := oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "TRUSTAGE-GLOBAL", TokenType: "Bearer"})
	return &http.Client{
		Transport:     NewServiceAuthTransport(base, src, allow),
		CheckRedirect: ServiceAuthRedirectPolicy(allow),
	}
}

func TestConnectCall_TokenOnlyForRoutesAndServiceAuthHosts(t *testing.T) {
	t.Parallel()

	routes, err := ParseConnectRoutes("ledger.v1.=http://ledger.platform.svc:8080")
	require.NoError(t, err)

	tests := []struct {
		name     string
		hosts    string
		service  string
		endpoint string
		want     string
	}{
		{
			name:     "workflow endpoint on an arbitrary .svc host gets no token",
			service:  "evil.v1.Steal",
			endpoint: "http://attacker-pod.tenant-ns.svc:9000",
			want:     "",
		},
		{
			name:     "workflow endpoint listed in TRUSTAGE_SERVICE_AUTH_HOSTS gets the token",
			hosts:    "billing.platform.svc",
			service:  "billing.v1.Billing",
			endpoint: "http://billing.platform.svc:9000",
			want:     "Bearer TRUSTAGE-GLOBAL",
		},
		{
			name:    "operator route host gets the token",
			service: "ledger.v1.Ledger",
			want:    "Bearer TRUSTAGE-GLOBAL",
		},
		{
			name:     "endpoint on the route host but another port gets no token",
			service:  "other.v1.X",
			endpoint: "http://ledger.platform.svc:9999",
			want:     "",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			rec := &tokenRecorder{}
			srv := rec.server(t)
			allow := ConnectServiceTokenAllow(routes, mustHosts(t, tc.hosts))
			adapter := NewConnectCallAdapter(connectTokenClient(srv, allow), routes)

			input := map[string]any{"service": tc.service, "rpc": "Call"}
			if tc.endpoint != "" {
				input["endpoint"] = tc.endpoint
			}
			_, execErr := adapter.Execute(context.Background(), &connector.ExecuteRequest{Input: input})
			require.Nil(t, execErr)
			require.Equal(t, []string{tc.want}, rec.got())
		})
	}
}

// Operator routes and workflow endpoints use separate clients: endpoints go
// through the egress guard, routes do not.
func TestConnectCall_EndpointsUseTheEndpointClient(t *testing.T) {
	t.Parallel()

	routeRec, endpointRec := &tokenRecorder{}, &tokenRecorder{}
	routeSrv, endpointSrv := routeRec.server(t), endpointRec.server(t)
	routes, err := ParseConnectRoutes("ledger.v1.=http://ledger.platform.svc")
	require.NoError(t, err)

	adapter := NewConnectCallAdapter(connectTokenClient(routeSrv, nil), routes,
		WithConnectEndpointClient(connectTokenClient(endpointSrv, nil)))

	_, execErr := adapter.Execute(context.Background(), &connector.ExecuteRequest{Input: map[string]any{
		"service": "ledger.v1.Ledger", "rpc": "Call",
	}})
	require.Nil(t, execErr)
	_, execErr = adapter.Execute(context.Background(), &connector.ExecuteRequest{Input: map[string]any{
		"service": "loans.v1.Loans", "rpc": "Call", "endpoint": "http://loans.platform.svc",
	}})
	require.Nil(t, execErr)

	require.Len(t, routeRec.got(), 1, "the route call uses the route client")
	require.Len(t, endpointRec.got(), 1, "the workflow endpoint uses the endpoint client")
}

// The endpoint client is the egress-guarded one: a trusted name that
// resolves to cloud metadata is never dialed.
func TestConnectCall_EndpointClientBlocksMetadataResolution(t *testing.T) {
	t.Parallel()

	g := newEgressGuard(newFakeResolver(map[string][][]string{
		"loans.platform.svc": {{"169.254.169.254"}},
	}), isPrivateIP)
	adapter := NewConnectCallAdapter(&http.Client{}, nil, WithConnectEndpointClient(guardedClient(g)))

	_, execErr := adapter.Execute(context.Background(), &connector.ExecuteRequest{Input: map[string]any{
		"service": "loans.v1.Loans", "rpc": "Call", "endpoint": "http://loans.platform.svc",
	}})
	require.NotNil(t, execErr)
	require.Contains(t, execErr.Message, "egress dial blocked")
}

func TestParseConnectRoutes_RejectsIPLiteralHosts(t *testing.T) {
	t.Parallel()

	for _, base := range []string{
		"http://10.43.0.5:8080", "http://127.0.0.1:1", "http://[::1]:80", "http://[fe80::1%25eth0]",
	} {
		_, err := ParseConnectRoutes("ledger.v1.=" + base)
		require.Error(t, err, base)
		if err != nil {
			require.Contains(t, err.Error(), "DNS name", base)
		}
	}
}

// A redirect may not leave the token-bearing hosts once a hop carried the
// token; a hop that carried none is held only to the egress checks.
func TestServiceAuthRedirectPolicy_LeavingTheAllowedSet(t *testing.T) {
	t.Parallel()

	allow := mustHosts(t, "billing.platform.svc").Allows
	policy := trustTestGuard().serviceAuthRedirectPolicy(allow)
	mk := func(raw string) *http.Request {
		r, err := http.NewRequestWithContext(context.Background(), http.MethodGet, raw, nil)
		require.NoError(t, err)
		return r
	}

	require.ErrorIs(t,
		policy(mk("http://public.example/"), []*http.Request{mk("http://billing.platform.svc/")}),
		errServiceAuthRedirect)
	require.NoError(t,
		policy(mk("http://public.example/"), []*http.Request{mk("http://other.platform.svc/")}),
		"a request that never carried the token may follow an egress-valid redirect")
}
