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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/antinvestor/service-trustage/connector"
)

const (
	connectCallType        = "connect.call"
	connectCallDisplayName = "Connect RPC Call"

	// connectCallDefaultTimeout bounds one outbound process command. It is set
	// on the per-target http.Client at construction (client-level timeout), not
	// as a per-call micro-budget.
	connectCallDefaultTimeout = 30 * time.Second

	// connectCallDefaultAttempts is the total number of attempts the adapter
	// itself makes. Only transport failures and the two Connect codes that
	// mean "the server did not process this" are retried here; everything else
	// is handed straight back to the engine.
	connectCallDefaultAttempts = 2

	connectCallRetryBackoff = 250 * time.Millisecond

	connectProtocolVersionHeader = "Connect-Protocol-Version"
	connectProtocolVersion       = "1"
)

// ErrConnectTargetIncomplete is returned by NewConnectCallAdapter when a target
// is missing its service name, base URL, or HTTP client.
var ErrConnectTargetIncomplete = errors.New("connect target requires service, base_url and client")

// ConnectTarget describes one Connect service the engine is allowed to call.
// Targets are operator configuration, never workflow input: a contract may only
// name a service that was wired in here, which is why the generic SSRF guard
// used by webhook.call/http.request does not apply to this adapter (it would
// also block in-cluster and mesh addresses, which are exactly the targets here).
type ConnectTarget struct {
	// Service is the fully qualified proto service name, e.g.
	// "finance.v1.GovernanceService".
	Service string

	// BaseURL is the root the service is reachable on. The procedure path
	// "/<service>/<rpc>" is appended to it.
	BaseURL string

	// Client carries the engine's workload identity (mTLS / bearer). Build it
	// with frame's client manager or the workload API helper — never
	// &http.Client{}.
	Client *http.Client

	// Timeout is the per-client timeout applied to a copy of Client at
	// construction. Zero means connectCallDefaultTimeout.
	Timeout time.Duration
}

type connectTarget struct {
	baseURL string
	client  *http.Client
}

// ConnectCallAdapter invokes a unary Connect RPC on a pre-configured service
// using the JSON codec.
//
// It exists for the GFOS process layer (GFOS_ARCHITECTURE §10.3): trustage owns
// process time and calls finance's process-command RPCs, always carrying the
// ProcessContext (instance_id / execution_id and the policy hashes pinned at
// instance start, P10). The instance and execution ids are taken from the
// engine's own execution metadata, not from workflow payload, so a contract
// cannot forge them.
//
// Failures are returned as classified connector.ExecutionError values, which the
// engine turns into an on_failure transition: a fault delays or stalls a
// process, it never crashes the instance and never forces a domain transition.
type ConnectCallAdapter struct {
	targets  map[string]connectTarget
	attempts int
	backoff  time.Duration
}

// NewConnectCallAdapter builds the adapter over the configured targets.
func NewConnectCallAdapter(targets ...ConnectTarget) (*ConnectCallAdapter, error) {
	resolved := make(map[string]connectTarget, len(targets))

	for _, t := range targets {
		if t.Service == "" || t.BaseURL == "" || t.Client == nil {
			return nil, fmt.Errorf("%w: %q", ErrConnectTargetIncomplete, t.Service)
		}

		timeout := t.Timeout
		if timeout <= 0 {
			timeout = connectCallDefaultTimeout
		}

		// Copy the client so the timeout is owned by this target and the
		// caller's shared client is left untouched.
		client := *t.Client
		client.Timeout = timeout

		resolved[t.Service] = connectTarget{
			baseURL: strings.TrimSuffix(t.BaseURL, "/"),
			client:  &client,
		}
	}

	return &ConnectCallAdapter{
		targets:  resolved,
		attempts: connectCallDefaultAttempts,
		backoff:  connectCallRetryBackoff,
	}, nil
}

func (a *ConnectCallAdapter) Type() string        { return connectCallType }
func (a *ConnectCallAdapter) DisplayName() string { return connectCallDisplayName }

// Targets returns the fully qualified service names this adapter can reach.
// Registration paths use it to reject a definition that names an unknown target.
func (a *ConnectCallAdapter) Targets() []string {
	names := make([]string, 0, len(a.targets))
	for name := range a.targets {
		names = append(names, name)
	}

	return names
}

func (a *ConnectCallAdapter) InputSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"required": ["service", "rpc", "request"],
		"properties": {
			"service": {"type": "string", "description": "fully qualified proto service name"},
			"rpc": {"type": "string", "description": "unary method name"},
			"request": {
				"type": "object",
				"required": ["process"],
				"properties": {
					"process": {
						"type": "object",
						"required": ["instance_id", "execution_id", "workflow"],
						"properties": {
							"instance_id": {"type": "string"},
							"execution_id": {"type": "string"},
							"workflow": {"type": "string"},
							"constitution_hash": {"type": "string"},
							"security_policy_hash": {"type": "string"}
						}
					}
				}
			}
		}
	}`)
}

func (a *ConnectCallAdapter) ConfigSchema() json.RawMessage {
	return json.RawMessage(`{"type": "object"}`)
}

func (a *ConnectCallAdapter) OutputSchema() json.RawMessage {
	return json.RawMessage(`{"type": "object", "description": "RPC response with proto field names"}`)
}

// Validate checks the step input without calling anything: the target must be
// configured and the ProcessContext must be present.
func (a *ConnectCallAdapter) Validate(req *connector.ExecuteRequest) error {
	service, _ := req.Input["service"].(string)
	rpc, _ := req.Input["rpc"].(string)

	if service == "" || rpc == "" {
		return errors.New("service and rpc are required")
	}

	if _, ok := a.targets[service]; !ok {
		return fmt.Errorf("connect target %q is not configured", service)
	}

	request, _ := req.Input["request"].(map[string]any)
	if _, ok := request["process"].(map[string]any); !ok {
		return errors.New("request.process (ProcessContext) is required")
	}

	return nil
}

func (a *ConnectCallAdapter) Execute(
	ctx context.Context,
	req *connector.ExecuteRequest,
) (*connector.ExecuteResponse, *connector.ExecutionError) {
	service, _ := req.Input["service"].(string)
	rpc, _ := req.Input["rpc"].(string)

	target, ok := a.targets[service]
	if !ok {
		return nil, &connector.ExecutionError{
			Class:   connector.ErrorFatal,
			Code:    "TARGET_NOT_CONFIGURED",
			Message: fmt.Sprintf("connect target %q is not configured", service),
		}
	}

	if rpc == "" {
		return nil, &connector.ExecutionError{
			Class:   connector.ErrorFatal,
			Code:    "MISSING_RPC",
			Message: "rpc is required",
		}
	}

	body, execErr := connectRequestBody(req)
	if execErr != nil {
		return nil, execErr
	}

	url := target.baseURL + "/" + service + "/" + rpc

	parsed, execErr := a.doWithRetries(ctx, target.client, url, body, req.IdempotencyKey)
	if execErr != nil {
		return nil, execErr
	}

	return &connector.ExecuteResponse{
		Output: parsed,
		Metadata: map[string]any{
			"service": service,
			"rpc":     rpc,
		},
	}, nil
}

// connectRequestBody renders the request payload, forcing the ProcessContext
// identifiers to the engine's own values (P10: a contract forwards the pinned
// hashes, but it never chooses the instance or execution it claims to be).
func connectRequestBody(req *connector.ExecuteRequest) ([]byte, *connector.ExecutionError) {
	request, _ := req.Input["request"].(map[string]any)
	if request == nil {
		request = map[string]any{}
	}

	process, ok := request["process"].(map[string]any)
	if !ok {
		return nil, &connector.ExecutionError{
			Class:   connector.ErrorFatal,
			Code:    "MISSING_PROCESS_CONTEXT",
			Message: "request.process (ProcessContext) is required for a process command",
		}
	}

	instanceID := req.Metadata["instance_id"]
	executionID := req.Metadata["execution_id"]

	if instanceID == "" || executionID == "" {
		return nil, &connector.ExecutionError{
			Class:   connector.ErrorFatal,
			Code:    "MISSING_EXECUTION_IDENTITY",
			Message: "engine did not supply instance_id/execution_id metadata",
		}
	}

	// Copy so the step definition in the parsed spec is never mutated.
	outProcess := make(map[string]any, len(process)+3) //nolint:mnd // three engine-owned fields
	for k, v := range process {
		outProcess[k] = v
	}

	outProcess["instance_id"] = instanceID
	outProcess["execution_id"] = executionID

	if workflow := req.Metadata["workflow"]; workflow != "" {
		outProcess["workflow"] = workflow
	}

	outRequest := make(map[string]any, len(request))
	for k, v := range request {
		outRequest[k] = v
	}

	outRequest["process"] = outProcess

	body, err := json.Marshal(outRequest)
	if err != nil {
		return nil, &connector.ExecutionError{
			Class:   connector.ErrorFatal,
			Code:    "MARSHAL_ERROR",
			Message: fmt.Sprintf("failed to marshal request: %v", err),
		}
	}

	return body, nil
}

// doWithRetries performs the call, repeating only failures that mean the server
// did not process the command. Re-delivery is safe because the request carries
// the same execution id and Idempotency-Key on every attempt.
func (a *ConnectCallAdapter) doWithRetries(
	ctx context.Context,
	client *http.Client,
	url string,
	body []byte,
	idempotencyKey string,
) (map[string]any, *connector.ExecutionError) {
	var lastErr *connector.ExecutionError

	for attempt := 1; attempt <= a.attempts; attempt++ {
		parsed, execErr := doConnectCall(ctx, client, url, body, idempotencyKey)
		if execErr == nil {
			return parsed, nil
		}

		lastErr = execErr

		if attempt == a.attempts || !connectCallRetryable(execErr.Code) {
			break
		}

		select {
		case <-ctx.Done():
			return nil, lastErr
		case <-time.After(a.backoff * time.Duration(attempt)):
		}
	}

	return nil, lastErr
}

// connectCallRetryable reports whether the adapter may repeat the call itself.
// Only "the server never got to it" outcomes qualify; a refusal, a policy
// denial or a server-side internal error is handed to the workflow instead.
func connectCallRetryable(code string) bool {
	switch code {
	case "TRANSPORT_ERROR", "UNAVAILABLE", "RESOURCE_EXHAUSTED":
		return true
	default:
		return false
	}
}

func doConnectCall(
	ctx context.Context,
	client *http.Client,
	url string,
	body []byte,
	idempotencyKey string,
) (map[string]any, *connector.ExecutionError) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, &connector.ExecutionError{
			Class:   connector.ErrorFatal,
			Code:    "REQUEST_ERROR",
			Message: fmt.Sprintf("failed to create request: %v", err),
		}
	}

	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set(connectProtocolVersionHeader, connectProtocolVersion)

	if idempotencyKey != "" {
		httpReq.Header.Set("Idempotency-Key", idempotencyKey)
	}

	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, transportExecutionError(err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBody))
	if err != nil {
		return nil, &connector.ExecutionError{
			Class:   connector.ErrorRetryable,
			Code:    "READ_ERROR",
			Message: fmt.Sprintf("failed to read response: %v", err),
		}
	}

	if resp.StatusCode != http.StatusOK {
		return nil, connectErrorFromBody(resp.StatusCode, respBody)
	}

	parsed := map[string]any{}
	if len(respBody) > 0 {
		if err = json.Unmarshal(respBody, &parsed); err != nil {
			return nil, &connector.ExecutionError{
				Class:   connector.ErrorFatal,
				Code:    "DECODE_ERROR",
				Message: fmt.Sprintf("response was not a JSON object: %v", err),
			}
		}
	}

	normalised, _ := normaliseProtoNames(parsed).(map[string]any)

	return normalised, nil
}

// transportExecutionError classifies a failure that never produced a response.
func transportExecutionError(err error) *connector.ExecutionError {
	if errors.Is(err, context.DeadlineExceeded) || isTimeoutError(err) {
		return &connector.ExecutionError{
			Class:   connector.ErrorExternalDependency,
			Code:    "DEADLINE_EXCEEDED",
			Message: fmt.Sprintf("process command timed out: %v", err),
		}
	}

	if errors.Is(err, context.Canceled) {
		return &connector.ExecutionError{
			Class:   connector.ErrorRetryable,
			Code:    "CANCELED",
			Message: err.Error(),
		}
	}

	return &connector.ExecutionError{
		Class:   connector.ErrorExternalDependency,
		Code:    "TRANSPORT_ERROR",
		Message: fmt.Sprintf("connect call failed: %v", err),
	}
}

func isTimeoutError(err error) bool {
	var timeoutErr interface{ Timeout() bool }

	return errors.As(err, &timeoutErr) && timeoutErr.Timeout()
}

// connectErrorEnvelope is the Connect unary error body.
type connectErrorEnvelope struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// connectErrorFromBody maps a Connect error code onto a connector error class.
//
// Only "not processed" outcomes are marked retryable/external_dependency so the
// engine's retry policy may repeat them. Every refusal — a domain transition
// finance will not make, a policy denial, a pinned-hash mismatch — is fatal, so
// the step's on_failure branch runs and the contract stalls rather than looping.
func connectErrorFromBody(status int, body []byte) *connector.ExecutionError {
	var envelope connectErrorEnvelope
	_ = json.Unmarshal(body, &envelope)

	code := envelope.Code
	message := envelope.Message

	if message == "" {
		message = truncateBody(string(body))
	}

	if code == "" {
		// Not a Connect error body (proxy, gateway, mesh); fall back to HTTP.
		execErr := classifyHTTPStatus(status, string(body))
		if execErr == nil {
			execErr = &connector.ExecutionError{
				Class:   connector.ErrorRetryable,
				Code:    fmt.Sprintf("HTTP_%d", status),
				Message: truncateBody(string(body)),
			}
		}

		return execErr
	}

	class := connector.ErrorFatal

	switch code {
	case "unavailable":
		class = connector.ErrorExternalDependency
	case "resource_exhausted":
		class = connector.ErrorRetryable
	case "deadline_exceeded":
		class = connector.ErrorExternalDependency
	}

	return &connector.ExecutionError{
		Class:   class,
		Code:    strings.ToUpper(code),
		Message: truncateBody(message),
		Details: map[string]any{"http_status": status},
	}
}

// normaliseProtoNames rewrites lowerCamelCase JSON keys to the proto field
// names contracts are written against (output.next_period, not
// output.nextPeriod). Keys that are not plain camelCase identifiers — map keys,
// Struct payloads, anything already snake_case — are left exactly as they are.
func normaliseProtoNames(value any) any {
	switch v := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))

		for k, val := range v {
			key := k
			if snake, ok := protoFieldName(k); ok {
				if _, clash := v[snake]; !clash {
					key = snake
				}
			}

			out[key] = normaliseProtoNames(val)
		}

		return out
	case []any:
		out := make([]any, len(v))
		for i, val := range v {
			out[i] = normaliseProtoNames(val)
		}

		return out
	default:
		return value
	}
}

// protoFieldName converts a lowerCamelCase identifier to snake_case. It reports
// false when the key is not a lowerCamelCase identifier with at least one
// uppercase letter, so unrelated keys are never rewritten.
func protoFieldName(key string) (string, bool) {
	if key == "" || key[0] < 'a' || key[0] > 'z' {
		return "", false
	}

	hasUpper := false

	var b strings.Builder

	for i := range len(key) {
		c := key[i]

		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			b.WriteByte(c)
		case c >= 'A' && c <= 'Z':
			hasUpper = true

			b.WriteByte('_')
			b.WriteByte(c - 'A' + 'a')
		default:
			return "", false
		}
	}

	if !hasUpper {
		return "", false
	}

	return b.String(), true
}
