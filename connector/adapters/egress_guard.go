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
	"strings"
	"time"
)

const (
	// maxEgressRedirects matches net/http's default redirect limit.
	maxEgressRedirects = 10

	egressDialTimeout   = 30 * time.Second
	egressDialKeepAlive = 30 * time.Second
)

// ipResolver is the subset of *net.Resolver the guard needs.
type ipResolver interface {
	LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error)
}

// egressGuard enforces the SSRF policy for workflow-step HTTP calls at three
// points: URL validation before a request is built, every redirect hop, and
// the TCP dial. The dial resolves the host itself, checks every address and
// connects only to an address it checked, so a DNS answer that changes
// between validation and connect (rebinding) cannot reach an internal target.
type egressGuard struct {
	resolver ipResolver
	blocked  func(net.IP) bool
	dialer   *net.Dialer
}

func newEgressGuard(resolver ipResolver, blocked func(net.IP) bool) *egressGuard {
	return &egressGuard{
		resolver: resolver,
		blocked:  blocked,
		dialer: &net.Dialer{
			Timeout:   egressDialTimeout,
			KeepAlive: egressDialKeepAlive,
		},
	}
}

//nolint:gochecknoglobals // stateless process-wide guard over the system resolver
var defaultEgressGuard = newEgressGuard(net.DefaultResolver, isPrivateIP)

// EgressTransport returns an HTTP transport for workflow steps that call
// user-supplied URLs. Its dialer refuses private and reserved addresses for
// hosts outside the trusted suffixes. It never uses an environment proxy:
// through a proxy the dial would only see the proxy's address.
func EgressTransport() *http.Transport {
	return defaultEgressGuard.transport()
}

// EgressCheckRedirect is the redirect policy paired with EgressTransport: each
// hop is validated like the original URL, up to maxEgressRedirects hops.
func EgressCheckRedirect(req *http.Request, via []*http.Request) error {
	return defaultEgressGuard.checkRedirect(req, via)
}

func (g *egressGuard) transport() *http.Transport {
	base, ok := http.DefaultTransport.(*http.Transport)
	var t *http.Transport
	if ok {
		t = base.Clone()
	} else {
		t = &http.Transport{}
	}
	t.Proxy = nil
	t.DialContext = g.dialContext
	return t
}

func (g *egressGuard) checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxEgressRedirects {
		return fmt.Errorf("stopped after %d redirects", maxEgressRedirects)
	}
	if err := g.validateParsed(req.Context(), req.URL); err != nil {
		return fmt.Errorf("redirect to %s blocked: %w", req.URL.Redacted(), err)
	}
	return nil
}

// validate checks that rawURL is safe to call.
func (g *egressGuard) validate(ctx context.Context, rawURL string) error {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid URL: %w", err)
	}
	return g.validateParsed(ctx, parsed)
}

func (g *egressGuard) validateParsed(ctx context.Context, parsed *url.URL) error {
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "https" && scheme != "http" {
		return fmt.Errorf("unsupported scheme %q: only http and https are allowed", parsed.Scheme)
	}

	hostname := parsed.Hostname()
	if hostname == "" {
		return errors.New("URL must have a hostname")
	}

	// Trusted hosts are operator topology; their names may only resolve
	// inside the cluster, so validation does not depend on DNS for them.
	if isTrustedHostname(hostname) {
		return nil
	}

	_, err := g.allowedAddrs(ctx, hostname)
	return err
}

// allowedAddrs resolves hostname and returns the addresses that may be
// dialed. Trusted hosts (DNS names only, never literals) may resolve to
// private addresses but never to link-local, unspecified or multicast ones,
// which is where cloud metadata lives. Any other host fails if it is an
// internal name, cannot be resolved, resolves to nothing, or has any
// blocked address.
func (g *egressGuard) allowedAddrs(ctx context.Context, hostname string) ([]net.IP, error) {
	lower := strings.ToLower(strings.TrimSuffix(hostname, "."))
	trusted := isTrustedHostname(hostname)

	// ".svc.cluster.local" is trusted but would otherwise hit the ".local" rule.
	if !trusted && isInternalHostname(lower) {
		return nil, fmt.Errorf("URL hostname %q is not allowed: internal hostname", hostname)
	}

	addrs, err := g.resolver.LookupIPAddr(ctx, hostname)
	if err != nil {
		return nil, fmt.Errorf("URL hostname %q cannot resolve: %w", hostname, err)
	}
	if len(addrs) == 0 {
		return nil, fmt.Errorf("URL hostname %q cannot resolve: no addresses", hostname)
	}

	ips := make([]net.IP, 0, len(addrs))
	for _, a := range addrs {
		if a.IP == nil || (trusted && blockedForTrusted(a.IP)) || (!trusted && g.blocked(a.IP)) {
			return nil, fmt.Errorf("URL hostname %q resolves to private IP %s", hostname, a.IP)
		}
		ips = append(ips, a.IP)
	}
	return ips, nil
}

// dialContext resolves and checks the host, then connects to the checked
// addresses only, in resolver order.
func (g *egressGuard) dialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("egress dial %q: %w", addr, err)
	}

	ips, err := g.allowedAddrs(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("egress dial blocked: %w", err)
	}

	var errs []error
	for _, ip := range ips {
		conn, dialErr := g.dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if dialErr == nil {
			return conn, nil
		}
		errs = append(errs, dialErr)
		if ctx.Err() != nil {
			break
		}
	}
	return nil, fmt.Errorf("egress dial %s: %w", addr, errors.Join(errs...))
}

// blockedForTrusted reports addresses no trusted name may resolve to.
func blockedForTrusted(ip net.IP) bool {
	return ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast()
}

func isInternalHostname(lower string) bool {
	return lower == "localhost" || lower == "metadata.google.internal" ||
		strings.HasSuffix(lower, ".localhost") ||
		strings.HasSuffix(lower, ".internal") || strings.HasSuffix(lower, ".local")
}
