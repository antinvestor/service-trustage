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

	return isBlockedIPv6Transition(ip)
}

// IPv6 ranges that carry or reach an IPv4 address.
//
//nolint:gochecknoglobals // immutable CIDR tables
var (
	ipv4CompatibleNet = mustParseCIDR("::/96")          // deprecated IPv4-compatible
	teredoNet         = mustParseCIDR("2001::/32")      // Teredo tunnelling
	nat64WellKnownNet = mustParseCIDR("64:ff9b::/96")   // NAT64, RFC 6052
	nat64LocalNet     = mustParseCIDR("64:ff9b:1::/48") // local-use NAT64, RFC 8215
	sixToFourNet      = mustParseCIDR("2002::/16")      // 6to4, RFC 3056
)

// isBlockedIPv6Transition blocks IPv6 addresses that tunnel or translate to
// IPv4. IPv4-compatible, Teredo and local-use NAT64 addresses are always
// blocked. Well-known NAT64 and 6to4 addresses are blocked when the IPv4
// address they embed is private.
func isBlockedIPv6Transition(ip net.IP) bool {
	if ip.To4() != nil {
		return false // IPv4 or IPv4-mapped: checked against the IPv4 ranges
	}
	ip16 := ip.To16()
	if ip16 == nil {
		return false
	}

	switch {
	case ipv4CompatibleNet.Contains(ip16), teredoNet.Contains(ip16), nat64LocalNet.Contains(ip16):
		return true
	case nat64WellKnownNet.Contains(ip16):
		return isPrivateIP(net.IPv4(ip16[12], ip16[13], ip16[14], ip16[15]))
	case sixToFourNet.Contains(ip16):
		return isPrivateIP(net.IPv4(ip16[2], ip16[3], ip16[4], ip16[5]))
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
// Only well-formed DNS names with at least one label before the suffix
// qualify (see validDNSName). An IP literal never does, including an IPv6
// literal with a zone: "[::1%25.svc]" has Hostname "::1%.svc", which ends in
// ".svc" but dials ::1. Neither does a name with a numeric label, such as
// "127.0.0.1.svc", "2130706433.svc" or "0x7f.0.0.1.svc", which some
// resolvers and libraries read as an address. A bare suffix ("svc") is not
// a host; see bareSuffixIsHost for operator-listed hosts.
func isTrustedHostname(hostname string) bool {
	host := strings.ToLower(strings.TrimSuffix(hostname, "."))
	if !validDNSName(host) {
		return false
	}

	for _, suffix := range trustedHostSuffixes() {
		if rest, ok := strings.CutSuffix(host, suffix); ok && rest != "" {
			return true
		}
		if host == strings.TrimPrefix(suffix, ".") && bareSuffixIsHost(suffix) {
			return true
		}
	}
	return false
}

// bareSuffixIsHost reports whether a host equal to the suffix itself is
// trusted. The Kubernetes defaults are domains, never hosts ("svc" is not a
// Service). An operator entry with two or more labels, such as
// "api.example.org", may name a single gateway host.
func bareSuffixIsHost(suffix string) bool {
	for _, d := range defaultTrustedHostSuffixes {
		if suffix == d {
			return false
		}
	}
	return strings.Count(strings.TrimPrefix(suffix, "."), ".") >= 1
}

// maxDNSLabelLen is the RFC 1035 label limit.
const maxDNSLabelLen = 63

// validDNSName reports whether host (lower-case, no trailing dot) is a
// well-formed DNS name: dot-separated labels of 1-63 letters, digits, '-' or
// '_', not starting or ending with '-', none of them numeric ("10", "0x7f"), so the name can never be read as
// an IP address in any notation.
func validDNSName(host string) bool {
	if host == "" {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > maxDNSLabelLen || isNumericLabel(label) ||
			label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' && c != '_' {
				return false
			}
		}
	}
	return true
}

// isNumericLabel reports labels that inet_aton-style parsers accept as an
// address part: decimal or octal digits, or 0x-prefixed hex.
func isNumericLabel(label string) bool {
	digits := label
	isHex := false
	if len(label) > 2 && (label[:2] == "0x" || label[:2] == "0X") {
		digits, isHex = label[2:], true
	}
	for _, c := range digits {
		switch {
		case c >= '0' && c <= '9':
		case isHex && ((c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')):
		default:
			return false
		}
	}
	return true
}
