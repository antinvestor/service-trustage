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
	"net/http"
	"net/url"
	"strings"

	"github.com/pitabwire/util"

	"github.com/antinvestor/service-trustage/connector"
)

// Step auth modes, set on a step as `auth: {mode: ...}`.
const (
	// StepAuthModeNone sends only the credentials the step itself declares
	// (auth_header, headers, api_key). It is the default.
	StepAuthModeNone = "none"
	// StepAuthModeService attaches trustage's own service token. Allowed only
	// for hosts listed in TRUSTAGE_SERVICE_AUTH_HOSTS.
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
// ServiceAuthRedirectPolicy over the same hosts. Without it those steps fail.
func WithServiceAuthClient(client *http.Client) StepAuthOption {
	return func(s *stepAuth) { s.serviceClient = client }
}

// WithServiceAuthHosts sets the hosts that may receive the service token
// (TRUSTAGE_SERVICE_AUTH_HOSTS). Without it auth mode "service" is refused.
func WithServiceAuthHosts(hosts ServiceAuthHosts) StepAuthOption {
	return func(s *stepAuth) { s.hosts = hosts }
}

// WithImplicitServiceAuthForTrustedHosts keeps the old implicit behaviour for
// one release: a step without an `auth` input whose host is in
// TRUSTAGE_SERVICE_AUTH_HOSTS and that sets no Authorization header gets the
// service token as if it had declared auth mode "service".
func WithImplicitServiceAuthForTrustedHosts(enabled bool) StepAuthOption {
	return func(s *stepAuth) { s.implicit = enabled }
}

type stepAuth struct {
	serviceClient *http.Client
	hosts         ServiceAuthHosts
	implicit      bool
	guard         *egressGuard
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
	ctx context.Context,
	req *connector.ExecuteRequest,
	target *url.URL,
	hasExplicitAuth bool,
	defaultClient *http.Client,
) (*http.Client, *connector.ExecutionError) {
	mode, declared, modeErr := stepAuthMode(req.Input)
	if modeErr != nil {
		return nil, modeErr
	}

	allowed := s.hosts.Allows(target)

	if !declared {
		if s.implicit && allowed && !hasExplicitAuth && s.serviceClient != nil {
			logServiceAuthUse(ctx, req, target, true)
			return s.serviceClient, nil
		}
		return defaultClient, nil
	}

	if mode == StepAuthModeNone {
		return defaultClient, nil
	}

	switch {
	case !allowed:
		return nil, &connector.ExecutionError{
			Class: connector.ErrorFatal,
			Code:  "SERVICE_AUTH_HOST_NOT_ALLOWED",
			Message: fmt.Sprintf(
				"auth mode %q is only allowed for hosts listed in %s; %q is not",
				StepAuthModeService, ServiceAuthHostsEnv, target.Host,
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

	logServiceAuthUse(ctx, req, target, false)
	return s.serviceClient, nil
}

// logServiceAuthUse records every step that sends trustage's identity.
func logServiceAuthUse(ctx context.Context, req *connector.ExecuteRequest, target *url.URL, implicit bool) {
	util.Log(ctx).Info("workflow step sends trustage service token",
		"host", target.Host,
		"implicit", implicit,
		"workflow", req.Metadata["workflow"],
		"tenant_id", req.Metadata["tenant_id"],
		"instance_id", req.Metadata["instance_id"],
		"execution_id", req.Metadata["execution_id"],
	)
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
	return isTrustedHostname(u.Hostname())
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
	ctx context.Context,
	req *connector.ExecuteRequest,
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
	return s.clientFor(ctx, req, target, inputHasAuthorization(req.Input), defaultClient)
}
