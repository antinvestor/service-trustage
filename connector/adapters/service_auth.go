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

package adapters

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"golang.org/x/oauth2"
)

// ServiceAuthHostsEnv names the exact hosts a workflow step may send
// trustage's service token to with auth mode "service". It is separate from
// TRUSTAGE_URL_TRUSTED_HOST_SUFFIXES: that list only exempts hosts from the
// private-address check, while this one hands out trustage's identity.
const ServiceAuthHostsEnv = "TRUSTAGE_SERVICE_AUTH_HOSTS"

// ServiceAuthHosts is the parsed TRUSTAGE_SERVICE_AUTH_HOSTS allowlist. An
// entry is a DNS name ("billing.platform.svc"), matching any port, or a
// name and port ("billing.platform.svc:8080"), matching only that port.
// Empty means no host may receive the token.
type ServiceAuthHosts struct {
	entries []serviceAuthHost
}

type serviceAuthHost struct {
	host string
	port string // "" matches any port
}

// ParseServiceAuthHosts parses a comma-separated host allowlist. Each entry
// is a DNS name (see validDNSName), optionally with a port from 1 to 65535:
// no scheme, path, wildcard, IP literal or empty port. Entries are
// scheme-agnostic: a listed host gets the token over http and https alike,
// as in-cluster Service traffic is commonly plain http.
func ParseServiceAuthHosts(spec string) (ServiceAuthHosts, error) {
	var out ServiceAuthHosts
	for _, raw := range strings.Split(spec, ",") {
		entry := strings.ToLower(strings.TrimSpace(raw))
		if entry == "" {
			continue
		}
		invalid := func(why string) (ServiceAuthHosts, error) {
			return ServiceAuthHosts{}, fmt.Errorf("%s entry %q: %s", ServiceAuthHostsEnv, raw, why)
		}

		host, port := entry, ""
		if strings.Contains(entry, ":") {
			h, p, err := net.SplitHostPort(entry)
			if err != nil {
				return invalid("want host or host:port")
			}
			if !validPort(p) {
				return invalid("port must be 1-65535")
			}
			host, port = h, p
		}
		host = strings.TrimSuffix(host, ".")
		if !validDNSName(host) {
			return invalid("host must be a DNS name (no IP, wildcard, scheme or path)")
		}
		out.entries = append(out.entries, serviceAuthHost{host: host, port: port})
	}
	return out, nil
}

// Empty reports whether no host is allowed.
func (h ServiceAuthHosts) Empty() bool { return len(h.entries) == 0 }

// Allows reports whether u's host may receive the service token.
func (h ServiceAuthHosts) Allows(u *url.URL) bool {
	host, port, ok := urlHostPort(u)
	if !ok {
		return false
	}
	for _, e := range h.entries {
		if e.host == host && (e.port == "" || e.port == port) {
			return true
		}
	}
	return false
}

// urlHostPort returns u's normalised DNS host and effective port, or false
// when the host is not a valid DNS name.
func urlHostPort(u *url.URL) (string, string, bool) {
	if u == nil {
		return "", "", false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if !validDNSName(host) {
		return "", "", false
	}
	return host, effectivePort(u), true
}

func validPort(p string) bool {
	n, err := strconv.Atoi(p)
	return err == nil && n >= 1 && n <= 65535 && strconv.Itoa(n) == p
}

func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if strings.EqualFold(u.Scheme, "https") {
		return "443"
	}
	return "80"
}

// HostAllowFunc decides whether a request URL may carry the service token.
type HostAllowFunc func(*url.URL) bool

// NewServiceAuthTransport returns a transport that adds the bearer token from
// source to requests whose URL allow accepts, and strips Authorization from
// every other request. The check runs on each round trip, so a redirect hop
// to another host never carries the token even if the redirect policy lets
// it through. A nil source attaches nothing.
//
// source must not fetch tokens through base when base is the egress-guarded
// transport, which blocks the in-cluster identity provider. Token fetches
// give up when the request context ends.
func NewServiceAuthTransport(base http.RoundTripper, source oauth2.TokenSource, allow HostAllowFunc) http.RoundTripper {
	t := &serviceAuthTransport{base: base, allow: allow}
	if source != nil {
		t.source = oauth2.ReuseTokenSource(nil, source)
	}
	return t
}

type serviceAuthTransport struct {
	base   http.RoundTripper
	source oauth2.TokenSource
	allow  HostAllowFunc
}

func (t *serviceAuthTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.source == nil || t.allow == nil || !t.allow(req.URL) {
		if req.Header.Get("Authorization") == "" {
			return t.base.RoundTrip(req)
		}
		clone := req.Clone(req.Context())
		clone.Header.Del("Authorization")
		return t.base.RoundTrip(clone)
	}

	token, err := tokenWithContext(req.Context(), t.source)
	if err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, fmt.Errorf("fetch trustage service token: %w", err)
	}

	clone := req.Clone(req.Context())
	token.SetAuthHeader(clone)
	return t.base.RoundTrip(clone)
}

// CloseIdleConnections lets http.Client.CloseIdleConnections reach base.
func (t *serviceAuthTransport) CloseIdleConnections() {
	if c, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

// tokenWithContext returns source's token, or ctx's error if ctx ends
// first. oauth2.TokenSource has no context, and Frame's sources fetch with
// the context they were built with, so a slow identity provider would
// otherwise hold the step past its timeout. The abandoned fetch is bounded
// by the token client's own timeout.
func tokenWithContext(ctx context.Context, source oauth2.TokenSource) (*oauth2.Token, error) {
	type result struct {
		token *oauth2.Token
		err   error
	}
	done := make(chan result, 1)
	go func() {
		token, err := source.Token()
		done <- result{token: token, err: err}
	}()

	select {
	case r := <-done:
		return r.token, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

var errServiceAuthRedirect = errors.New("redirect crosses the service-token host boundary")

// ServiceAuthRedirectPolicy is the redirect policy for a client that may
// carry the service token. A redirect may not change whether the request is
// token-bearing: from an allowed host it may only go to allowed hosts, and
// from a host that is not allowed it may never reach an allowed one, where
// the token would be attached to a path and method the redirecting host
// chose. Every hop also passes the egress checks.
func ServiceAuthRedirectPolicy(allow HostAllowFunc) func(*http.Request, []*http.Request) error {
	return defaultEgressGuard.serviceAuthRedirectPolicy(allow)
}

func (g *egressGuard) serviceAuthRedirectPolicy(allow HostAllowFunc) func(*http.Request, []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if allow != nil && len(via) > 0 {
			want := allow(via[0].URL)
			for _, hop := range append(via[1:len(via):len(via)], req) {
				if allow(hop.URL) != want {
					return fmt.Errorf("service-authenticated request to %s refused: %w",
						req.URL.Redacted(), errServiceAuthRedirect)
				}
			}
		}
		return g.checkRedirect(req, via)
	}
}
