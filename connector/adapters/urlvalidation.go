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
	"fmt"
	"net"
	"net/netip"
	"os"
	"strings"
)

// trustedURLHostSuffixesEnv lists hostname suffixes (comma-separated) whose
// resolved IPs are exempted from the private-IP SSRF check. Defaults cover
// Kubernetes' in-cluster Service DNS, which intentionally resolves to
// private ClusterIPs and is the canonical way services call each other.
//
// Operators with non-default cluster domains, sidecar meshes, or
// authenticated internal registries can extend the list via env. Suffixes
// are matched case-insensitively against the *hostname* (no scheme/port);
// the leading dot is optional and added automatically if missing.
const trustedURLHostSuffixesEnv = "TRUSTAGE_URL_TRUSTED_HOST_SUFFIXES"

// defaultTrustedHostSuffixes is consulted when the env var is unset or
// empty. ".svc" + ".svc.cluster.local" together cover both short and FQDN
// forms produced by Kubernetes service discovery.
// Intentional package-level default; never mutated at runtime.
//
//nolint:gochecknoglobals // immutable default list
var defaultTrustedHostSuffixes = []string{".svc", ".svc.cluster.local"}

// validateExternalURL checks that a URL is safe to call (no SSRF to internal
// networks). It fails closed: a host that cannot be resolved is rejected.
//
// Hostnames matching a trusted suffix (see trustedURLHostSuffixesEnv) skip
// the private-IP check because in those cases the private address comes
// from the operator's intentional cluster topology, not user-supplied
// data steering us to an internal target.
//
// Validation alone is a check-time decision; callers must also send the
// request through EgressTransport and EgressCheckRedirect so redirects and
// the connect-time address are held to the same policy.
func validateExternalURL(ctx context.Context, rawURL string) error {
	return defaultEgressGuard.validate(ctx, rawURL)
}

// trustedHostSuffixes returns the active suffix list, sourcing from env
// when set and falling back to defaultTrustedHostSuffixes otherwise.
// Suffixes are normalised to lower-case with a leading dot.
func trustedHostSuffixes() []string {
	raw := strings.TrimSpace(os.Getenv(trustedURLHostSuffixesEnv))
	if raw == "" {
		return defaultTrustedHostSuffixes
	}

	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		s := strings.ToLower(strings.TrimSpace(p))
		if s == "" {
			continue
		}
		if !strings.HasPrefix(s, ".") {
			s = "." + s
		}
		out = append(out, s)
	}
	if len(out) == 0 {
		return defaultTrustedHostSuffixes
	}
	return out
}

// isPrivateIP returns true if the IP address is in a private/reserved range.
func isPrivateIP(ip net.IP) bool {
	privateRanges := []struct {
		network *net.IPNet
	}{
		{mustParseCIDR("10.0.0.0/8")},
		{mustParseCIDR("172.16.0.0/12")},
		{mustParseCIDR("192.168.0.0/16")},
		{mustParseCIDR("127.0.0.0/8")},
		{mustParseCIDR("169.254.0.0/16")}, // Link-local.
		{mustParseCIDR("100.64.0.0/10")},  // Carrier-grade NAT.
		{mustParseCIDR("::1/128")},        // IPv6 loopback.
		{mustParseCIDR("fc00::/7")},       // IPv6 unique local.
		{mustParseCIDR("fe80::/10")},      // IPv6 link-local.
		{mustParseCIDR("fd00::/8")},       // IPv6 unique local.
		{mustParseCIDR("0.0.0.0/8")},      // This network.
		{mustParseCIDR("198.18.0.0/15")},  // Benchmark testing.
		{mustParseCIDR("224.0.0.0/4")},    // Multicast.
		{mustParseCIDR("240.0.0.0/4")},    // Reserved.
	}

	if ip.IsUnspecified() || ip.IsLoopback() || ip.IsPrivate() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() {
		return true
	}

	for _, r := range privateRanges {
		if r.network.Contains(ip) {
			return true
		}
	}

	return false
}

func mustParseCIDR(s string) *net.IPNet {
	_, network, err := net.ParseCIDR(s)
	if err != nil {
		panic(fmt.Sprintf("invalid CIDR %q: %v", s, err))
	}

	return network
}

// isTrustedHostname reports whether hostname, as url.URL.Hostname returns
// it, is a DNS name under a trusted suffix. One trailing dot (a fully
// qualified name) and case are ignored.
//
// Only real DNS names qualify. An IP literal never does, including an IPv6
// literal with a zone: "[::1%25.svc]" has Hostname "::1%.svc", which ends in
// ".svc" but dials ::1. Neither does a name whose labels before the suffix
// spell an IP address ("127.0.0.1.svc"), which only a hostile resolver
// answers.
func isTrustedHostname(hostname string) bool {
	host := strings.ToLower(strings.TrimSuffix(hostname, "."))
	if host == "" || strings.ContainsAny(host, "%:[]") || strings.HasSuffix(host, ".") {
		return false
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return false
	}

	for _, suffix := range trustedHostSuffixes() {
		bare := strings.TrimPrefix(suffix, ".")
		if host == bare {
			return true
		}
		if rest, ok := strings.CutSuffix(host, suffix); ok && rest != "" {
			if _, err := netip.ParseAddr(rest); err == nil {
				return false
			}
			return true
		}
	}
	return false
}
