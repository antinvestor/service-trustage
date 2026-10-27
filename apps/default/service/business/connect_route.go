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

package business

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/pitabwire/frame/v3/security"
	"github.com/pitabwire/util"

	"github.com/antinvestor/service-trustage/apps/default/service/models"
	"github.com/antinvestor/service-trustage/apps/default/service/repository"
	"github.com/antinvestor/service-trustage/connector/adapters"
)

const maxConnectRoutePrefixLen = 200

var connectRoutePrefixPattern = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z0-9_]+)*\.$`)

// ConnectRouteListing is every connect.call route in force.
type ConnectRouteListing struct {
	// Operator routes from TRUSTAGE_CONNECT_ROUTES; they take precedence.
	Operator adapters.ConnectRoutes
	// Registered routes, ordered by prefix.
	Registered []*models.ConnectRoute
}

// ConnectRouteBusiness manages the connect.call routes calling services
// register for themselves.
//
// Trustage calls a route with its own service token, so registration is
// guarded: only internal service accounts may register; the prefix must be
// a proto package prefix; the base URL must be a bare http(s) origin on the
// host allowlist; the first registrant owns a prefix, and no other service
// may register it or a prefix overlapping it.
//
// Operator routes (TRUSTAGE_CONNECT_ROUTES) always win at resolution. To
// keep the two tables from disagreeing, a registration overlapping an
// operator prefix is refused, except one for exactly the operator's prefix
// and base URL, which is stored so the operator entry can later be dropped
// without a gap.
type ConnectRouteBusiness interface {
	RegisterConnectRoute(ctx context.Context, prefix, baseURL string) (*models.ConnectRoute, error)
	ListConnectRoutes(ctx context.Context) (*ConnectRouteListing, error)
}

type connectRouteBusiness struct {
	repo     repository.ConnectRouteRepository
	operator adapters.ConnectRoutes
	hosts    []string
}

// NewConnectRouteBusiness creates a ConnectRouteBusiness. operator are the
// TRUSTAGE_CONNECT_ROUTES routes; hostSpec is TRUSTAGE_CONNECT_ROUTE_HOSTS
// (see ParseConnectRouteHosts).
func NewConnectRouteBusiness(
	repo repository.ConnectRouteRepository,
	operator adapters.ConnectRoutes,
	hostSpec string,
) (ConnectRouteBusiness, error) {
	hosts, err := ParseConnectRouteHosts(hostSpec)
	if err != nil {
		return nil, err
	}

	return &connectRouteBusiness{repo: repo, operator: operator, hosts: hosts}, nil
}

// ParseConnectRouteHosts parses a comma-separated host allowlist. Each
// entry is an exact host name or "*.<suffix>", which matches any host
// ending in ".<suffix>". An empty spec allows no host.
func ParseConnectRouteHosts(spec string) ([]string, error) {
	var hosts []string

	for _, entry := range strings.Split(spec, ",") {
		entry = strings.ToLower(strings.TrimSpace(entry))
		if entry == "" {
			continue
		}

		name := strings.TrimPrefix(entry, "*.")
		if name == "" || strings.ContainsAny(name, "*/:@?# ") || strings.HasPrefix(name, ".") ||
			strings.HasSuffix(name, ".") {
			return nil, fmt.Errorf("connect route host pattern %q: want <host> or *.<suffix>", entry)
		}

		hosts = append(hosts, entry)
	}

	return hosts, nil
}

func (b *connectRouteBusiness) hostAllowed(host string) bool {
	for _, pattern := range b.hosts {
		if suffix, wildcard := strings.CutPrefix(pattern, "*"); wildcard {
			if len(host) > len(suffix) && strings.HasSuffix(host, suffix) {
				return true
			}
			continue
		}

		if host == pattern {
			return true
		}
	}

	return false
}

func (b *connectRouteBusiness) RegisterConnectRoute(
	ctx context.Context,
	prefix, baseURL string,
) (*models.ConnectRoute, error) {
	claims := security.ClaimsFromContext(ctx)
	if claims == nil || !claims.IsInternalSystem() {
		return nil, fmt.Errorf("%w: only internal service accounts may register connect routes",
			ErrConnectRouteForbidden)
	}

	owner := strings.TrimSpace(claims.Subject)
	if owner == "" {
		return nil, fmt.Errorf("%w: caller has no subject to own the route", ErrConnectRouteForbidden)
	}

	if err := validateConnectRoutePrefix(prefix); err != nil {
		return nil, err
	}

	base, host, err := normaliseConnectRouteBaseURL(baseURL)
	if err != nil {
		return nil, err
	}

	if !b.hostAllowed(host) {
		return nil, fmt.Errorf("%w: host %q is not on the TRUSTAGE_CONNECT_ROUTE_HOSTS allowlist",
			ErrConnectRouteForbidden, host)
	}

	if conflictErr := b.checkOperatorConflict(prefix, base); conflictErr != nil {
		return nil, conflictErr
	}

	route := &models.ConnectRoute{Prefix: prefix, BaseURL: base, Owner: owner}

	saved, err := b.repo.Register(ctx, route, func(existing []*models.ConnectRoute) error {
		return checkConnectRouteOwnership(existing, prefix, owner)
	})
	if err != nil {
		return nil, err
	}

	util.Log(ctx).Info("connect route registered",
		"prefix", saved.Prefix, "base_url", saved.BaseURL, "owner", saved.Owner)

	return saved, nil
}

func (b *connectRouteBusiness) ListConnectRoutes(ctx context.Context) (*ConnectRouteListing, error) {
	registered, err := b.repo.ListAll(ctx)
	if err != nil {
		return nil, err
	}

	return &ConnectRouteListing{Operator: b.operator, Registered: registered}, nil
}

func validateConnectRoutePrefix(prefix string) error {
	if len(prefix) > maxConnectRoutePrefixLen || !connectRoutePrefixPattern.MatchString(prefix) {
		return fmt.Errorf(`%w: prefix %q must be a proto package prefix ending in ".", e.g. "stawi.v1."`,
			ErrConnectRouteInvalid, prefix)
	}

	return nil
}

// normaliseConnectRouteBaseURL accepts only a bare absolute http(s) origin
// (scheme, host, optional port) and returns it lower-cased with its host.
func normaliseConnectRouteBaseURL(raw string) (string, string, error) {
	invalid := func(reason string) (string, string, error) {
		return "", "", fmt.Errorf("%w: base url %q %s", ErrConnectRouteInvalid, raw, reason)
	}

	if raw == "" || strings.ContainsAny(raw, "@?#\\ \t\r\n") {
		return invalid("must be scheme://host[:port] without userinfo, query or fragment")
	}

	parsed, err := url.Parse(raw)
	if err != nil {
		return invalid("does not parse")
	}

	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return invalid("must be absolute http(s)")
	}

	if parsed.Opaque != "" || parsed.User != nil || parsed.Host == "" {
		return invalid("must name a host")
	}

	if parsed.Path != "" && parsed.Path != "/" {
		return invalid("must not carry a path")
	}

	host := strings.ToLower(parsed.Hostname())
	if host == "" || strings.Contains(host, ":") {
		return invalid("must name a host")
	}

	origin := host
	if port := parsed.Port(); port != "" {
		origin = host + ":" + port
	}

	return scheme + "://" + origin, host, nil
}

// checkOperatorConflict refuses a registration whose prefix overlaps an
// operator route, unless it repeats that route exactly.
func (b *connectRouteBusiness) checkOperatorConflict(prefix, base string) error {
	for _, op := range b.operator {
		if !prefixesOverlap(op.Prefix, prefix) {
			continue
		}

		if op.Prefix == prefix && strings.EqualFold(strings.TrimRight(op.BaseURL, "/"), base) {
			continue
		}

		return fmt.Errorf("%w: prefix %q overlaps operator route %q (TRUSTAGE_CONNECT_ROUTES takes precedence)",
			ErrConnectRouteOperatorConflict, prefix, op.Prefix)
	}

	return nil
}

// checkConnectRouteOwnership refuses a registration when the prefix, or a
// prefix overlapping it, belongs to another owner.
func checkConnectRouteOwnership(existing []*models.ConnectRoute, prefix, owner string) error {
	for _, route := range existing {
		if route.Owner == owner || !prefixesOverlap(route.Prefix, prefix) {
			continue
		}

		if route.Prefix == prefix {
			return fmt.Errorf("%w: prefix %q is registered by another service", ErrConnectRouteForbidden, prefix)
		}

		return fmt.Errorf("%w: prefix %q overlaps %q, registered by another service",
			ErrConnectRouteForbidden, prefix, route.Prefix)
	}

	return nil
}

func prefixesOverlap(a, b string) bool {
	return strings.HasPrefix(a, b) || strings.HasPrefix(b, a)
}
