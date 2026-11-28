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

//nolint:testpackage // package-local: exercises unexported SSRF guard internals.
package adapters

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

// fakeResolver answers lookups from a per-host script. Each lookup of a host
// consumes the next answer; the last answer repeats.
type fakeResolver struct {
	mu      sync.Mutex
	answers map[string][][]string
	calls   map[string]int
	err     error
}

func newFakeResolver(answers map[string][][]string) *fakeResolver {
	return &fakeResolver{answers: answers, calls: map[string]int{}}
}

func (r *fakeResolver) LookupIPAddr(_ context.Context, host string) ([]net.IPAddr, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.err != nil {
		return nil, r.err
	}
	if ip := net.ParseIP(host); ip != nil {
		return []net.IPAddr{{IP: ip}}, nil
	}
	script, ok := r.answers[host]
	if !ok || len(script) == 0 {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	idx := r.calls[host]
	if idx >= len(script) {
		idx = len(script) - 1
	}
	r.calls[host]++

	out := make([]net.IPAddr, 0, len(script[idx]))
	for _, s := range script[idx] {
		out = append(out, net.IPAddr{IP: net.ParseIP(s)})
	}
	return out, nil
}

// loopbackIsPublic treats 127.0.0.0/8 as public so httptest servers stand in
// for internet hosts, while every other private range stays blocked.
func loopbackIsPublic(ip net.IP) bool {
	return !ip.IsLoopback() && isPrivateIP(ip)
}

func guardedClient(g *egressGuard) *http.Client {
	return &http.Client{Transport: g.transport(), CheckRedirect: g.checkRedirect}
}

func serverPort(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	return u.Port()
}

func TestEgressGuard_ValidateFailsClosedOnDNSError(t *testing.T) {
	t.Parallel()

	g := newEgressGuard(&fakeResolver{err: errors.New("SERVFAIL")}, isPrivateIP)
	err := g.validate(context.Background(), "https://unresolvable.example/hook")
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot resolve")
}

func TestEgressGuard_ValidateRejectsHostWithNoAddresses(t *testing.T) {
	t.Parallel()

	g := newEgressGuard(newFakeResolver(map[string][][]string{"empty.example": {{}}}), isPrivateIP)
	require.Error(t, g.validate(context.Background(), "https://empty.example/"))
}

func TestEgressGuard_ValidateBlocksPrivateAndReservedAddresses(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"rfc1918":           "10.1.2.3",
		"loopback":          "127.0.0.1",
		"metadata":          "169.254.169.254",
		"ipv6 loopback":     "::1",
		"ipv4-mapped ipv6":  "::ffff:127.0.0.1",
		"unspecified":       "0.0.0.0",
		"ipv6 unspecified":  "::",
		"mixed public+priv": "",
	}
	for name, ip := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			answer := []string{ip}
			if ip == "" {
				answer = []string{"93.184.216.34", "10.0.0.1"}
			}
			g := newEgressGuard(newFakeResolver(map[string][][]string{"target.example": {answer}}), isPrivateIP)
			err := g.validate(context.Background(), "https://target.example/")
			require.Error(t, err)
			require.Contains(t, err.Error(), "private IP")
		})
	}
}

func TestEgressGuard_ValidateAllowsPublicAndTrustedHosts(t *testing.T) {
	t.Parallel()

	g := newEgressGuard(newFakeResolver(map[string][][]string{
		"api.example.com": {{"93.184.216.34"}},
	}), isPrivateIP)
	require.NoError(t, g.validate(context.Background(), "https://api.example.com/v1"))
	// Trusted cluster DNS resolves to private ClusterIPs by design.
	require.NoError(t, g.validate(context.Background(), "http://crawler.product-opportunities.svc/tick"))
}

// A public host that redirects to an internal address must not be followed.
func TestEgressGuard_RedirectToPrivateIPIsBlocked(t *testing.T) {
	t.Parallel()

	var internalHits atomic.Int32
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		internalHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer internal.Close()

	public := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(
			w,
			r,
			"http://metadata.attacker.example:"+serverPort(t, internal)+"/latest/meta-data",
			http.StatusFound,
		)
	}))
	defer public.Close()

	g := newEgressGuard(newFakeResolver(map[string][][]string{
		"public.example":            {{"127.0.0.1"}},
		"metadata.attacker.example": {{"10.0.0.7"}},
	}), loopbackIsPublic)

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet,
		"http://public.example:"+serverPort(t, public)+"/start", nil)
	require.NoError(t, err)

	resp, err := guardedClient(g).Do(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	require.Error(t, err)
	require.Contains(t, err.Error(), "private IP")
	require.Zero(t, internalHits.Load())
}

func TestEgressGuard_RedirectToLiteralMetadataIPIsBlocked(t *testing.T) {
	t.Parallel()

	public := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data", http.StatusTemporaryRedirect)
	}))
	defer public.Close()

	g := newEgressGuard(newFakeResolver(map[string][][]string{"public.example": {{"127.0.0.1"}}}), loopbackIsPublic)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet,
		"http://public.example:"+serverPort(t, public)+"/", nil)
	require.NoError(t, err)

	resp, err := guardedClient(g).Do(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	require.Error(t, err)
	require.Contains(t, err.Error(), "private IP")
}

func TestEgressGuard_RedirectToPublicHostIsFollowed(t *testing.T) {
	t.Parallel()

	final := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("done"))
	}))
	defer final.Close()
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://final.example:"+serverPort(t, final)+"/", http.StatusFound)
	}))
	defer first.Close()

	g := newEgressGuard(newFakeResolver(map[string][][]string{
		"first.example": {{"127.0.0.1"}},
		"final.example": {{"127.0.0.1"}},
	}), loopbackIsPublic)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet,
		"http://first.example:"+serverPort(t, first)+"/", nil)
	require.NoError(t, err)

	resp, err := guardedClient(g).Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
}

func TestEgressGuard_RedirectLoopIsBounded(t *testing.T) {
	t.Parallel()

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://loop.example:"+serverPort(t, srv)+"/again", http.StatusFound)
	}))
	defer srv.Close()

	g := newEgressGuard(newFakeResolver(map[string][][]string{"loop.example": {{"127.0.0.1"}}}), loopbackIsPublic)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet,
		"http://loop.example:"+serverPort(t, srv)+"/", nil)
	require.NoError(t, err)

	resp, err := guardedClient(g).Do(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	require.Error(t, err)
	require.Contains(t, err.Error(), "redirects")
}

// DNS rebinding: the check-time lookup returns a public address, the
// connect-time lookup returns an internal one. The dial must re-check the
// address it actually connects to.
func TestEgressGuard_DNSRebindingIsBlockedAtDial(t *testing.T) {
	t.Parallel()

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	// First answer (validation) is "public" 127.0.0.1 under loopbackIsPublic;
	// every later answer (dial) is the internal 10.0.0.9.
	res := newFakeResolver(map[string][][]string{"rebind.example": {{"127.0.0.1"}, {"10.0.0.9"}}})
	g := newEgressGuard(res, loopbackIsPublic)
	target := "http://rebind.example:" + serverPort(t, srv) + "/"

	require.NoError(t, g.validate(context.Background(), target), "check-time lookup is public")

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, target, nil)
	require.NoError(t, err)
	resp, err := guardedClient(g).Do(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	require.Error(t, err)
	require.Contains(t, err.Error(), "private IP")
	require.Zero(t, hits.Load())
}

// The production predicate blocks loopback at dial time even when a caller
// skipped URL validation entirely.
func TestEgressGuard_DialBlocksLoopbackWithoutPriorValidation(t *testing.T) {
	t.Parallel()

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
	}))
	defer srv.Close()

	g := newEgressGuard(newFakeResolver(nil), isPrivateIP)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
	require.NoError(t, err)
	resp, err := guardedClient(g).Do(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	require.Error(t, err)
	require.Zero(t, hits.Load())
}

// Trusted cluster hosts keep their exemption at dial time too.
func TestEgressGuard_TrustedSuffixDialsPrivateAddress(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	g := newEgressGuard(newFakeResolver(map[string][][]string{
		"crawler.product-opportunities.svc": {{"127.0.0.1"}},
	}), isPrivateIP)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet,
		"http://crawler.product-opportunities.svc:"+serverPort(t, srv)+"/tick", nil)
	require.NoError(t, err)

	resp, err := guardedClient(g).Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
}

func TestEgressGuard_DialFailsClosedOnDNSError(t *testing.T) {
	t.Parallel()

	g := newEgressGuard(&fakeResolver{err: errors.New("SERVFAIL")}, isPrivateIP)
	_, err := g.dialContext(context.Background(), "tcp", "api.example.com:443")
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot resolve")
}

func TestEgressTransport_DoesNotUseEnvironmentProxy(t *testing.T) {
	t.Parallel()

	require.Nil(t, EgressTransport().Proxy,
		"a proxy would hide the real destination from the dial-time check")
}

// Hosts that end in a trusted suffix but are not DNS names: an IPv6 literal
// with a zone ("%25" in the URL) whose zone ends in ".svc", or a name whose
// labels before the suffix spell an IP address. None may get the trusted
// exemption.
func trustedSuffixSpoofURLs(port string) []string {
	return []string{
		"http://[::ffff:127.0.0.1%25.svc]:" + port + "/",
		"http://[::ffff:169.254.169.254%25.svc]:" + port + "/latest/meta-data",
		"http://[::1%25.svc]:" + port + "/",
		"http://[::1%25.svc.cluster.local]:" + port + "/",
		"http://[::ffff:127.0.0.1%25.SVC.]:" + port + "/",
		"http://127.0.0.1.svc:" + port + "/",
		"http://169.254.169.254.svc.cluster.local:" + port + "/",
		"http://127.0.0.1.svc.:" + port + "/",
	}
}

func TestEgressGuard_TrustedSuffixSpoofsAreNotTrusted(t *testing.T) {
	t.Parallel()

	// The system resolver answers IP literals (with their zone) itself, as
	// in production.
	g := newEgressGuard(net.DefaultResolver, isPrivateIP)

	for i := range trustedSuffixSpoofURLs("0") {
		t.Run(trustedSuffixSpoofURLs("PORT")[i], func(t *testing.T) {
			t.Parallel()

			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				hits.Add(1)
				w.WriteHeader(http.StatusOK)
			}))
			defer srv.Close()
			raw := trustedSuffixSpoofURLs(serverPort(t, srv))[i]

			u, err := url.Parse(raw)
			require.NoError(t, err)
			require.False(t, isTrustedURLHost(u), "isTrustedURLHost")
			require.Error(t, g.validate(context.Background(), raw), "validate")

			req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, raw, nil)
			require.NoError(t, err)
			resp, err := guardedClient(g).Do(req)
			if resp != nil {
				_ = resp.Body.Close()
			}
			require.Error(t, err, "dial must be blocked")
			require.Zero(t, hits.Load(), "a spoofed host must not reach the loopback server")
		})
	}
}

func TestIsTrustedHostname_TrailingDotAndCase(t *testing.T) {
	t.Parallel()

	tests := []struct {
		host string
		want bool
	}{
		{"api.platform.svc", true},
		{"api.platform.svc.", true},
		{"API.Platform.SVC", true},
		{"api.platform.svc.cluster.local.", true},
		{"svc", false},
		{"api.platform.svc..", false},
		{"example.svc.example.com", false},
		{"::1%.svc", false},
		{"10.0.0.1.svc", false},
		{"fd00--1.svc", true}, // a DNS label, not an address
		{"", false},
	}
	for _, tc := range tests {
		t.Run(tc.host, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, isTrustedHostname(tc.host))
		})
	}
}

func TestEgressGuard_TrustedNameNeverDialsMetadataOrLinkLocal(t *testing.T) {
	t.Parallel()

	for _, ip := range []string{"169.254.169.254", "fe80::1", "0.0.0.0", "::", "224.0.0.1"} {
		t.Run(ip, func(t *testing.T) {
			t.Parallel()
			g := newEgressGuard(newFakeResolver(map[string][][]string{
				"evil.platform.svc": {{ip}},
			}), isPrivateIP)
			_, err := g.dialContext(context.Background(), "tcp", net.JoinHostPort("evil.platform.svc", "80"))
			require.ErrorContains(t, err, "egress dial blocked")
		})
	}
}
