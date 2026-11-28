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
	"net/http"
	"net/url"
	"strings"

	"golang.org/x/oauth2"

	"github.com/antinvestor/service-trustage/connector"
)

// Step auth modes, set on a step as `auth: {mode: ...}`.
const (
	// StepAuthModeNone sends only the credentials the step itself declares
	// (auth_header, headers, api_key). It is the default.
	StepAuthModeNone = "none"
	// StepAuthModeService attaches trustage's own service token. Allowed only
	// for hosts matching TRUSTAGE_URL_TRUSTED_HOST_SUFFIXES.
	StepAuthModeService = "service"
)

// stepAuthInputSchema is the JSON schema of the `auth` step input.
const stepAuthInputSchema = `{
	"type": "object",
	"properties": {
		"mode": {"type": "string", "enum": ["none", "service"], "default": "none"}
	}
}`

// StepAuthOption configures how the http.request and webhook.call adapters
// authenticate their requests.
type StepAuthOption func(*stepAuth)

// WithServiceAuthClient sets the client used for steps with auth mode
// "service". Build it with NewServiceAuthTransport and
// ServiceAuthCheckRedirect. Without it those steps fail.
func WithServiceAuthClient(client *http.Client) StepAuthOption {
	return func(s *stepAuth) { s.serviceClient = client }
}

// WithImplicitServiceAuthForTrustedHosts keeps the old implicit behaviour for
// one release, for trusted hosts only: a step without an `auth` input that targets a trusted host
// and sets no Authorization header gets the service token as if it had
// declared auth mode "service". Untrusted hosts never get the token.
func WithImplicitServiceAuthForTrustedHosts(enabled bool) StepAuthOption {
	return func(s *stepAuth) { s.implicitTrusted = enabled }
}

type stepAuth struct {
	serviceClient   *http.Client
	implicitTrusted bool
	guard           *egressGuard
}

// withEgressGuard replaces the guard used for URL validation (tests only).
func withEgressGuard(g *egressGuard) StepAuthOption {
	return func(s *stepAuth) { s.guard = g }
}

func newStepAuth(opts []StepAuthOption) stepAuth {
	s := stepAuth{guard: defaultEgressGuard}
	for _, opt := range opts {
		opt(&s)
	}
	return s
}

// validateURL applies the SSRF policy to the step URL.
func (s stepAuth) validateURL(ctx context.Context, rawURL string) error {
	return s.guard.validate(ctx, rawURL)
}

// clientFor picks the HTTP client for one step request. defaultClient sends
// no platform credentials. hasExplicitAuth reports whether the step set its
// own Authorization header.
func (s stepAuth) clientFor(
	input map[string]any,
	target *url.URL,
	hasExplicitAuth bool,
	defaultClient *http.Client,
) (*http.Client, *connector.ExecutionError) {
	mode, declared, modeErr := stepAuthMode(input)
	if modeErr != nil {
		return nil, modeErr
	}

	trusted := isTrustedURLHost(target)

	if !declared {
		if s.implicitTrusted && trusted && !hasExplicitAuth && s.serviceClient != nil {
			return s.serviceClient, nil
		}
		return defaultClient, nil
	}

	if mode == StepAuthModeNone {
		return defaultClient, nil
	}

	switch {
	case !trusted:
		return nil, &connector.ExecutionError{
			Class: connector.ErrorFatal,
			Code:  "SERVICE_AUTH_UNTRUSTED_HOST",
			Message: fmt.Sprintf(
				"auth mode %q is only allowed for hosts matching %s; %q does not match",
				StepAuthModeService, trustedURLHostSuffixesEnv, target.Hostname(),
			),
		}
	case hasExplicitAuth:
		return nil, &connector.ExecutionError{
			Class:   connector.ErrorFatal,
			Code:    "INVALID_AUTH",
			Message: fmt.Sprintf("auth mode %q cannot be combined with an Authorization header", StepAuthModeService),
		}
	case s.serviceClient == nil:
		return nil, &connector.ExecutionError{
			Class:   connector.ErrorFatal,
			Code:    "SERVICE_AUTH_UNAVAILABLE",
			Message: "service authentication is not configured for this trustage deployment",
		}
	}

	return s.serviceClient, nil
}

// stepAuthMode reads `auth.mode`. declared is false when the step has no
// `auth` input at all.
func stepAuthMode(input map[string]any) (string, bool, *connector.ExecutionError) {
	raw, ok := input["auth"]
	if !ok || raw == nil {
		return StepAuthModeNone, false, nil
	}

	invalid := func(msg string) *connector.ExecutionError {
		return &connector.ExecutionError{Class: connector.ErrorFatal, Code: "INVALID_AUTH_MODE", Message: msg}
	}

	authObj, ok := raw.(map[string]any)
	if !ok {
		return "", true, invalid(`auth must be an object such as {"mode": "service"}`)
	}

	mode, _ := authObj["mode"].(string)
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", StepAuthModeNone:
		return StepAuthModeNone, true, nil
	case StepAuthModeService:
		return StepAuthModeService, true, nil
	default:
		return "", true, invalid(fmt.Sprintf("unsupported auth mode %q (want %q or %q)",
			mode, StepAuthModeNone, StepAuthModeService))
	}
}

func isTrustedURLHost(u *url.URL) bool {
	if u == nil {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	return host != "" && isTrustedHostSuffix(host)
}

// NewServiceAuthTransport returns a transport that adds the bearer token from
// source to requests whose host matches the trusted suffixes, and sends every
// other request without it. The check runs on each round trip, so a redirect
// hop to an untrusted host never carries the token even if the redirect
// policy lets it through.
//
// source must not fetch tokens through base: base is the egress-guarded
// transport, which blocks the in-cluster identity provider.
func NewServiceAuthTransport(base http.RoundTripper, source oauth2.TokenSource) http.RoundTripper {
	return &serviceAuthTransport{base: base, source: oauth2.ReuseTokenSource(nil, source)}
}

type serviceAuthTransport struct {
	base   http.RoundTripper
	source oauth2.TokenSource
}

func (t *serviceAuthTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if !isTrustedURLHost(req.URL) {
		if req.Header.Get("Authorization") == "" {
			return t.base.RoundTrip(req)
		}
		clone := req.Clone(req.Context())
		clone.Header.Del("Authorization")
		return t.base.RoundTrip(clone)
	}

	token, err := t.source.Token()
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

// ServiceAuthCheckRedirect is the redirect policy for the service-token
// client: each hop passes the egress checks and must stay on a trusted host.
func ServiceAuthCheckRedirect(req *http.Request, via []*http.Request) error {
	return defaultEgressGuard.serviceAuthCheckRedirect(req, via)
}

var errServiceAuthRedirect = errors.New("redirect leaves the trusted hosts")

func (g *egressGuard) serviceAuthCheckRedirect(req *http.Request, via []*http.Request) error {
	if !isTrustedURLHost(req.URL) {
		return fmt.Errorf("service-authenticated request to %s refused: %w",
			req.URL.Redacted(), errServiceAuthRedirect)
	}
	return g.checkRedirect(req, via)
}

// inputHasAuthorization reports whether the step sets its own Authorization
// header, through auth_header or headers.
func inputHasAuthorization(input map[string]any) bool {
	if v, ok := input["auth_header"].(string); ok && strings.TrimSpace(v) != "" {
		return true
	}
	headers, _ := input["headers"].(map[string]any)
	for k, v := range headers {
		if s, ok := v.(string); ok && strings.EqualFold(k, "Authorization") && strings.TrimSpace(s) != "" {
			return true
		}
	}
	return false
}

// resolveStepClient parses the step URL and picks its client.
func (s stepAuth) resolveStepClient(
	input map[string]any,
	rawURL string,
	defaultClient *http.Client,
) (*http.Client, *connector.ExecutionError) {
	target, err := url.Parse(rawURL)
	if err != nil {
		return nil, &connector.ExecutionError{
			Class:   connector.ErrorFatal,
			Code:    "INVALID_URL",
			Message: fmt.Sprintf("invalid URL: %v", err),
		}
	}
	return s.clientFor(input, target, inputHasAuthorization(input), defaultClient)
}
