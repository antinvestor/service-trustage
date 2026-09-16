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

//nolint:testpackage // package-local tests cover unexported transport helpers intentionally.
package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"connectrpc.com/connect"

	"github.com/antinvestor/service-trustage/apps/default/service/models"
	runtimev1 "github.com/antinvestor/service-trustage/gen/go/runtime/v1"
	"github.com/antinvestor/service-trustage/gen/go/runtime/v1/runtimev1connect"
)

// recordingAudit is the audit sink. failWith simulates an audit outage.
type recordingAudit struct {
	mu       sync.Mutex
	entries  []*models.WorkflowAuditEvent
	failWith error
}

func (r *recordingAudit) Append(_ context.Context, event *models.WorkflowAuditEvent) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.failWith != nil {
		return r.failWith
	}

	r.entries = append(r.entries, event)

	return nil
}

func (r *recordingAudit) all() []*models.WorkflowAuditEvent {
	r.mu.Lock()
	defer r.mu.Unlock()

	return append([]*models.WorkflowAuditEvent{}, r.entries...)
}

// stubRuntime answers the operator RPCs the interceptor audits.
type stubRuntime struct {
	runtimev1connect.UnimplementedRuntimeServiceHandler

	retryErr error
}

func (s *stubRuntime) RetryInstance(
	_ context.Context,
	req *connect.Request[runtimev1.RetryInstanceRequest],
) (*connect.Response[runtimev1.RetryInstanceResponse], error) {
	if s.retryErr != nil {
		return nil, s.retryErr
	}

	return connect.NewResponse(&runtimev1.RetryInstanceResponse{
		Execution: &runtimev1.WorkflowExecution{
			Id:         "exec-1",
			InstanceId: req.Msg.GetInstanceId(),
		},
	}), nil
}

func (s *stubRuntime) ListInstances(
	_ context.Context,
	_ *connect.Request[runtimev1.ListInstancesRequest],
) (*connect.Response[runtimev1.ListInstancesResponse], error) {
	return connect.NewResponse(&runtimev1.ListInstancesResponse{}), nil
}

func newOperatorAuditServer(
	t *testing.T,
	audit AuditEventAppender,
	stub *stubRuntime,
) runtimev1connect.RuntimeServiceClient {
	t.Helper()

	path, handler := runtimev1connect.NewRuntimeServiceHandler(
		stub,
		connect.WithInterceptors(NewOperatorAuditInterceptor(audit)),
	)

	mux := http.NewServeMux()
	mux.Handle(path, handler)

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	return runtimev1connect.NewRuntimeServiceClient(srv.Client(), srv.URL)
}

func TestOperatorAudit_RecordsHumanRetry(t *testing.T) {
	t.Parallel()

	audit := &recordingAudit{}
	client := newOperatorAuditServer(t, audit, &stubRuntime{})

	_, err := client.RetryInstance(context.Background(), connect.NewRequest(
		&runtimev1.RetryInstanceRequest{InstanceId: "inst-1"},
	))
	if err != nil {
		t.Fatalf("RetryInstance() error = %v", err)
	}

	entries := audit.all()
	if len(entries) != 1 {
		t.Fatalf("audit entries = %d, want 1", len(entries))
	}

	entry := entries[0]
	if entry.EventType != "operator.retry_instance" {
		t.Errorf("event type = %q", entry.EventType)
	}

	if entry.InstanceID != "inst-1" {
		t.Errorf("instance id = %q", entry.InstanceID)
	}

	var payload map[string]any
	if unmarshalErr := json.Unmarshal([]byte(entry.Payload), &payload); unmarshalErr != nil {
		t.Fatalf("payload not JSON: %v", unmarshalErr)
	}

	if payload["audit_class"] != AuditClassBestEffort {
		t.Errorf("audit_class = %v, want %s", payload["audit_class"], AuditClassBestEffort)
	}

	if payload["outcome"] != "COMPLETED" {
		t.Errorf("outcome = %v, want COMPLETED", payload["outcome"])
	}
}

func TestOperatorAudit_RecordsFailedOutcome(t *testing.T) {
	t.Parallel()

	audit := &recordingAudit{}
	stub := &stubRuntime{retryErr: connect.NewError(connect.CodeFailedPrecondition, errors.New("not retryable"))}
	client := newOperatorAuditServer(t, audit, stub)

	_, err := client.RetryInstance(context.Background(), connect.NewRequest(
		&runtimev1.RetryInstanceRequest{InstanceId: "inst-2"},
	))
	if err == nil {
		t.Fatal("expected the handler error to surface")
	}

	entries := audit.all()
	if len(entries) != 1 {
		t.Fatalf("audit entries = %d, want 1", len(entries))
	}

	var payload map[string]any
	if unmarshalErr := json.Unmarshal([]byte(entries[0].Payload), &payload); unmarshalErr != nil {
		t.Fatalf("payload not JSON: %v", unmarshalErr)
	}

	if payload["outcome"] != "FAILED" || payload["error_code"] != "failed_precondition" {
		t.Errorf("payload = %v, want a failed outcome with the connect code", payload)
	}
}

func TestOperatorAudit_ReadsAreNotAudited(t *testing.T) {
	t.Parallel()

	audit := &recordingAudit{}
	client := newOperatorAuditServer(t, audit, &stubRuntime{})

	if _, err := client.ListInstances(context.Background(), connect.NewRequest(
		&runtimev1.ListInstancesRequest{},
	)); err != nil {
		t.Fatalf("ListInstances() error = %v", err)
	}

	if got := len(audit.all()); got != 0 {
		t.Errorf("audit entries = %d, want 0 (reads are AUDIT_NOT_APPLICABLE)", got)
	}
}

func TestOperatorAudit_OutageDoesNotBlockTheEngine(t *testing.T) {
	t.Parallel()

	audit := &recordingAudit{failWith: errors.New("audit intake unavailable")}
	client := newOperatorAuditServer(t, audit, &stubRuntime{})

	resp, err := client.RetryInstance(context.Background(), connect.NewRequest(
		&runtimev1.RetryInstanceRequest{InstanceId: "inst-3"},
	))
	if err != nil {
		t.Fatalf("best-effort audit failure must not fail the RPC, got %v", err)
	}

	if resp.Msg.GetExecution().GetInstanceId() != "inst-3" {
		t.Errorf("response = %v", resp.Msg)
	}
}

func TestOperatorAudit_NilSinkIsSafe(t *testing.T) {
	t.Parallel()

	client := newOperatorAuditServer(t, nil, &stubRuntime{})

	if _, err := client.RetryInstance(context.Background(), connect.NewRequest(
		&runtimev1.RetryInstanceRequest{InstanceId: "inst-4"},
	)); err != nil {
		t.Fatalf("RetryInstance() error = %v", err)
	}
}

func TestAuditClassForProcedure(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"/runtime.v1.RuntimeService/RetryInstance":   AuditClassBestEffort,
		"/runtime.v1.RuntimeService/ResumeExecution": AuditClassBestEffort,
		"/runtime.v1.RuntimeService/ListInstances":   AuditClassNotApplicable,
		"/signal.v1.SignalService/SendSignal":        AuditClassNotApplicable,
	}

	for procedure, want := range cases {
		if got := AuditClassForProcedure(procedure); got != want {
			t.Errorf("AuditClassForProcedure(%q) = %q, want %q", procedure, got, want)
		}
	}
}
