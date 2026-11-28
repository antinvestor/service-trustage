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
	"net/url"

	"github.com/antinvestor/service-trustage/connector"
)

const (
	httpType        = "http.request"
	httpDisplayName = "HTTP Request"
)

// HTTPAdapter makes generic HTTP requests with support for query params,
// auth headers, and multiple body encoding types.
type HTTPAdapter struct {
	client *http.Client
	auth   stepAuth
}

// NewHTTPAdapter creates a new HTTPAdapter. client must not attach platform
// credentials: it carries only what the step declares. A step that declares
// auth mode "service" uses the client given by WithServiceAuthClient.
func NewHTTPAdapter(client *http.Client, opts ...StepAuthOption) *HTTPAdapter {
	return &HTTPAdapter{client: client, auth: newStepAuth(opts)}
}

func (a *HTTPAdapter) Type() string        { return httpType }
func (a *HTTPAdapter) DisplayName() string { return httpDisplayName }
func (a *HTTPAdapter) InputSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"required": ["url", "method"],
		"properties": {
			"url": {"type": "string", "format": "uri"},
			"method": {"type": "string", "enum": ["GET", "POST", "PUT", "PATCH", "DELETE"]},
			"headers": {"type": "object", "additionalProperties": {"type": "string"}},
			"query": {"type": "object", "additionalProperties": {"type": "string"}},
			"body": {"type": "object"},
			"auth_header": {"type": "string"},
			"auth": ` + stepAuthInputSchema + `
		}
	}`)
}

func (a *HTTPAdapter) ConfigSchema() json.RawMessage {
	return json.RawMessage(`{"type": "object"}`)
}

func (a *HTTPAdapter) OutputSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"status_code": {"type": "integer"},
			"headers": {"type": "object"},
			"body": {"type": "object"}
		}
	}`)
}

func (a *HTTPAdapter) Validate(req *connector.ExecuteRequest) error {
	if req.Input["url"] == nil {
		return errors.New("url is required")
	}

	if req.Input["method"] == nil {
		return errors.New("method is required")
	}

	return nil
}

func (a *HTTPAdapter) Execute( //nolint:funlen,gocognit // HTTP request building is inherently verbose
	ctx context.Context,
	req *connector.ExecuteRequest,
) (*connector.ExecuteResponse, *connector.ExecutionError) {
	// Apply per-adapter timeout so a slow target can't pin a worker goroutine.
	ctx, cancel := withAdapterTimeout(ctx)
	defer cancel()

	rawURL, _ := req.Input["url"].(string)
	method, _ := req.Input["method"].(string)

	client, authErr := a.auth.resolveStepClient(req.Input, rawURL, a.client)
	if authErr != nil {
		return nil, authErr
	}

	// SSRF protection: validate URL is not targeting internal networks.
	if ssrfErr := a.auth.validateURL(ctx, rawURL); ssrfErr != nil {
		return nil, &connector.ExecutionError{
			Class:   connector.ErrorFatal,
			Code:    "SSRF_BLOCKED",
			Message: fmt.Sprintf("URL not allowed: %v", ssrfErr),
		}
	}

	// Build URL with query params.
	parsedURL, err := url.Parse(rawURL)
	if err != nil {
		return nil, &connector.ExecutionError{
			Class:   connector.ErrorFatal,
			Code:    "INVALID_URL",
			Message: fmt.Sprintf("invalid URL: %v", err),
		}
	}

	if queryParams, ok := req.Input["query"].(map[string]any); ok {
		q := parsedURL.Query()

		for k, v := range queryParams {
			if s, sOk := v.(string); sOk {
				q.Set(k, s)
			}
		}

		parsedURL.RawQuery = q.Encode()
	}

	// Build body.
	var bodyReader io.Reader

	if body, ok := req.Input["body"]; ok {
		bodyBytes, marshalErr := json.Marshal(body)
		if marshalErr != nil {
			return nil, &connector.ExecutionError{
				Class:   connector.ErrorFatal,
				Code:    "MARSHAL_ERROR",
				Message: fmt.Sprintf("failed to marshal body: %v", marshalErr),
			}
		}

		bodyReader = bytes.NewReader(bodyBytes)
	}

	httpReq, err := http.NewRequestWithContext(ctx, method, parsedURL.String(), bodyReader)
	if err != nil {
		return nil, &connector.ExecutionError{
			Class:   connector.ErrorFatal,
			Code:    "REQUEST_ERROR",
			Message: fmt.Sprintf("failed to create request: %v", err),
		}
	}

	if bodyReader != nil {
		httpReq.Header.Set("Content-Type", "application/json")
	}

	// Set custom headers.
	if headers, ok := req.Input["headers"].(map[string]any); ok {
		for k, v := range headers {
			if s, sOk := v.(string); sOk {
				httpReq.Header.Set(k, s)
			}
		}
	}

	// Set auth header.
	if authHeader, ok := req.Input["auth_header"].(string); ok && authHeader != "" {
		httpReq.Header.Set("Authorization", authHeader)
	}

	// Set idempotency key header if provided.
	if req.IdempotencyKey != "" {
		httpReq.Header.Set("Idempotency-Key", req.IdempotencyKey)
	}

	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, &connector.ExecutionError{
			Class:   connector.ErrorExternalDependency,
			Code:    "HTTP_ERROR",
			Message: fmt.Sprintf("request failed: %v", err),
		}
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

	execErr := classifyHTTPStatus(resp.StatusCode, string(respBody))
	if execErr != nil {
		return nil, execErr
	}

	var parsedBody map[string]any
	if len(respBody) > 0 {
		_ = json.Unmarshal(respBody, &parsedBody)
	}

	respHeaders := make(map[string]any, len(resp.Header))
	for k, v := range resp.Header {
		if len(v) == 1 {
			respHeaders[k] = v[0]
		} else {
			respHeaders[k] = v
		}
	}

	return &connector.ExecuteResponse{
		Output: map[string]any{
			"status_code": resp.StatusCode,
			"headers":     respHeaders,
			"body":        parsedBody,
		},
		RawBody: respBody,
	}, nil
}
