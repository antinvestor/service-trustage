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

//nolint:testpackage // package-local adapter tests exercise unexported helpers intentionally.
package adapters

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/antinvestor/service-trustage/connector"
)

const (
	testService   = "finance.v1.GovernanceService"
	testRPC       = "AdvanceProposal"
	testProcedure = "/" + testService + "/" + testRPC

	testInstanceID  = "inst-01j0000000000000000000"
	testExecutionID = "exec-01j0000000000000000000"
)

// processServer is a real Connect handler standing in for finance's
// GovernanceService. It speaks the Connect protocol over httptest: the adapter
// under test is exercised against genuine wire framing, JSON codec and error
// envelopes, not a hand-rolled fake.
type processServer struct {
	mu sync.Mutex

	// calls records every request body the server saw.
	calls []map[string]any
	// headers records the Idempotency-Key of every request.
	idempotencyKeys []string

	// advanced counts how many times the command actually changed state.
	advanced int
	// seen deduplicates on execution_id the way an idempotent command table does.
	seen map[string]*structpb.Struct

	handler func(call int, req *structpb.Struct) (*structpb.Struct, error)
}

func newProcessServer(
	t *testing.T,
	handler func(call int, req *structpb.Struct) (*structpb.Struct, error),
) (*processServer, *httptest.Server) {
	t.Helper()

	srv := &processServer{seen: map[string]*structpb.Struct{}, handler: handler}

	mux := http.NewServeMux()
	mux.Handle(testProcedure, connect.NewUnaryHandler(
		testProcedure,
		func(
			_ context.Context,
			req *connect.Request[structpb.Struct],
		) (*connect.Response[structpb.Struct], error) {
			return srv.serve(req)
		},
	))

	httpSrv := httptest.NewServer(mux)
	t.Cleanup(httpSrv.Close)

	return srv, httpSrv
}

func (s *processServer) serve(
	req *connect.Request[structpb.Struct],
) (*connect.Response[structpb.Struct], error) {
	s.mu.Lock()

	body := req.Msg.AsMap()
	s.calls = append(s.calls, body)
	s.idempotencyKeys = append(s.idempotencyKeys, req.Header().Get("Idempotency-Key"))
	call := len(s.calls)

	if req.Header().Get(connectProtocolVersionHeader) != connectProtocolVersion {
		s.mu.Unlock()

		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("missing connect protocol header"))
	}

	executionID := executionIDOf(body)
	if cached, ok := s.seen[executionID]; ok {
		s.mu.Unlock()

		return connect.NewResponse(cached), nil
	}

	s.mu.Unlock()

	resp, err := s.handler(call, req.Msg)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.advanced++
	s.seen[executionID] = resp

	return connect.NewResponse(resp), nil
}

func (s *processServer) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return len(s.calls)
}

func (s *processServer) call(i int) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.calls[i]
}

func executionIDOf(body map[string]any) string {
	process, _ := body["process"].(map[string]any)
	id, _ := process["execution_id"].(string)

	return id
}

func mustStruct(t *testing.T, value map[string]any) *structpb.Struct {
	t.Helper()

	s, err := structpb.NewStruct(value)
	if err != nil {
		t.Fatalf("structpb.NewStruct: %v", err)
	}

	return s
}

func newAdapterFor(t *testing.T, baseURL string, timeout time.Duration) *ConnectCallAdapter {
	t.Helper()

	adapter, err := NewConnectCallAdapter(ConnectTarget{
		Service: testService,
		BaseURL: baseURL,
		Client:  &http.Client{},
		Timeout: timeout,
	})
	if err != nil {
		t.Fatalf("NewConnectCallAdapter: %v", err)
	}

	adapter.backoff = time.Millisecond

	return adapter
}

// processRequest is the step input a GFOS contract declares for a process
// command: the ProcessContext plus the command's own fields.
func processRequest() map[string]any {
	return map[string]any{
		"service": testService,
		"rpc":     testRPC,
		"request": map[string]any{
			"process": map[string]any{
				// A contract cannot choose these: the engine overwrites them.
				"instance_id":          "forged-instance",
				"execution_id":         "forged-execution",
				"workflow":             "proposal_lifecycle",
				"constitution_hash":    "0xc0",
				"security_policy_hash": "0x5e",
			},
			"proposal_id": "prop-1",
		},
	}
}

func executeRequest() *connector.ExecuteRequest {
	return &connector.ExecuteRequest{
		Input: processRequest(),
		Metadata: map[string]string{
			"instance_id":  testInstanceID,
			"execution_id": testExecutionID,
			"workflow":     "proposal_lifecycle",
		},
		IdempotencyKey: testExecutionID + ":1",
	}
}

func TestConnectCall_Success(t *testing.T) {
	t.Parallel()

	srv, httpSrv := newProcessServer(t, func(_ int, _ *structpb.Struct) (*structpb.Struct, error) {
		return mustStruct(t, map[string]any{
			"proposal": map[string]any{
				"state": "PROPOSAL_STATE_OPEN",
				// Emitted lowerCamelCase by the JSON codec; contracts read proto names.
				"securityPolicyHash": "0x5e",
			},
		}), nil
	})

	adapter := newAdapterFor(t, httpSrv.URL, 5*time.Second)

	resp, execErr := adapter.Execute(context.Background(), executeRequest())
	if execErr != nil {
		t.Fatalf("Execute() error = %v", execErr)
	}

	proposal, ok := resp.Output["proposal"].(map[string]any)
	if !ok {
		t.Fatalf("output.proposal missing: %v", resp.Output)
	}

	if proposal["state"] != "PROPOSAL_STATE_OPEN" {
		t.Errorf("output.proposal.state = %v, want PROPOSAL_STATE_OPEN", proposal["state"])
	}

	if proposal["security_policy_hash"] != "0x5e" {
		t.Errorf("response keys were not normalised to proto field names: %v", proposal)
	}

	// The engine's identity wins over anything the contract wrote.
	process, _ := srv.call(0)["process"].(map[string]any)
	if process["instance_id"] != testInstanceID || process["execution_id"] != testExecutionID {
		t.Errorf("ProcessContext ids = %v, want engine metadata", process)
	}

	// The pinned hashes the contract carries are forwarded untouched (P10).
	if process["constitution_hash"] != "0xc0" || process["security_policy_hash"] != "0x5e" {
		t.Errorf("pinned hashes were not forwarded: %v", process)
	}

	if process["workflow"] != "proposal_lifecycle" {
		t.Errorf("workflow = %v, want proposal_lifecycle", process["workflow"])
	}

	if srv.idempotencyKeys[0] != testExecutionID+":1" {
		t.Errorf("Idempotency-Key = %q", srv.idempotencyKeys[0])
	}
}

func TestConnectCall_RefusedCommandIsFatalAndNotRetried(t *testing.T) {
	t.Parallel()

	srv, httpSrv := newProcessServer(t, func(_ int, _ *structpb.Struct) (*structpb.Struct, error) {
		// finance refusing an invalid transition (ErrInvalidTransition).
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("invalid transition"))
	})

	adapter := newAdapterFor(t, httpSrv.URL, 5*time.Second)

	resp, execErr := adapter.Execute(context.Background(), executeRequest())
	if resp != nil || execErr == nil {
		t.Fatalf("expected a classified failure, got resp=%v err=%v", resp, execErr)
	}

	// Fatal: the engine must not retry a refusal, it must take the step's
	// on_failure branch so the contract stalls without forcing a transition.
	if execErr.Class != connector.ErrorFatal {
		t.Errorf("class = %s, want fatal", execErr.Class)
	}

	if execErr.Code != "FAILED_PRECONDITION" {
		t.Errorf("code = %s, want FAILED_PRECONDITION", execErr.Code)
	}

	if got := srv.callCount(); got != 1 {
		t.Errorf("refusal was retried %d times; only 'not processed' outcomes are safe to repeat", got-1)
	}
}

func TestConnectCall_UnavailableIsRetriedThenSucceeds(t *testing.T) {
	t.Parallel()

	srv, httpSrv := newProcessServer(t, func(call int, _ *structpb.Struct) (*structpb.Struct, error) {
		if call == 1 {
			return nil, connect.NewError(connect.CodeUnavailable, errors.New("finance restarting"))
		}

		return mustStruct(t, map[string]any{"proposal": map[string]any{"state": "PROPOSAL_STATE_OPEN"}}), nil
	})

	adapter := newAdapterFor(t, httpSrv.URL, 5*time.Second)

	resp, execErr := adapter.Execute(context.Background(), executeRequest())
	if execErr != nil {
		t.Fatalf("Execute() error = %v", execErr)
	}

	if resp.Output["proposal"] == nil {
		t.Fatalf("missing proposal in output: %v", resp.Output)
	}

	if got := srv.callCount(); got != 2 {
		t.Errorf("call count = %d, want 2 (one retry of an unavailable target)", got)
	}
}

func TestConnectCall_TimeoutSurfacesAsExternalDependency(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})

	srv, httpSrv := newProcessServer(t, func(_ int, _ *structpb.Struct) (*structpb.Struct, error) {
		<-release

		return mustStruct(t, map[string]any{}), nil
	})

	// Registered after the server so it runs before httptest's Close, which
	// blocks until outstanding requests return.
	t.Cleanup(func() { close(release) })

	// Per-client timeout set at construction, not a per-call micro-budget.
	adapter := newAdapterFor(t, httpSrv.URL, 150*time.Millisecond)

	start := time.Now()

	resp, execErr := adapter.Execute(context.Background(), executeRequest())
	if resp != nil || execErr == nil {
		t.Fatalf("expected a timeout failure, got resp=%v err=%v", resp, execErr)
	}

	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("client timeout was not applied: call took %s", elapsed)
	}

	if execErr.Code != "DEADLINE_EXCEEDED" {
		t.Errorf("code = %s, want DEADLINE_EXCEEDED", execErr.Code)
	}

	if execErr.Class != connector.ErrorExternalDependency {
		t.Errorf("class = %s, want external_dependency", execErr.Class)
	}

	// A command that may already be executing is never repeated by the adapter;
	// the engine's retry policy decides, with the same execution id.
	if got := srv.callCount(); got != 1 {
		t.Errorf("call count = %d, want 1", got)
	}
}

func TestConnectCall_IdempotentRedeliveryWithSameExecutionID(t *testing.T) {
	t.Parallel()

	srv, httpSrv := newProcessServer(t, func(_ int, _ *structpb.Struct) (*structpb.Struct, error) {
		return mustStruct(t, map[string]any{
			"proposal": map[string]any{"state": "PROPOSAL_STATE_OPEN"},
		}), nil
	})

	adapter := newAdapterFor(t, httpSrv.URL, 5*time.Second)

	first, execErr := adapter.Execute(context.Background(), executeRequest())
	if execErr != nil {
		t.Fatalf("first Execute() error = %v", execErr)
	}

	// NATS re-delivers the same execution: same execution id, same key.
	second, execErr := adapter.Execute(context.Background(), executeRequest())
	if execErr != nil {
		t.Fatalf("redelivered Execute() error = %v", execErr)
	}

	firstProposal, _ := first.Output["proposal"].(map[string]any)
	secondProposal, _ := second.Output["proposal"].(map[string]any)

	if firstProposal["state"] != secondProposal["state"] {
		t.Errorf("redelivery returned a different state: %v vs %v", firstProposal, secondProposal)
	}

	if srv.advanced != 1 {
		t.Errorf("command advanced %d times; redelivery must be deduplicated on execution_id", srv.advanced)
	}

	if srv.idempotencyKeys[0] != srv.idempotencyKeys[1] {
		t.Errorf("Idempotency-Key changed across redelivery: %v", srv.idempotencyKeys)
	}
}

func TestConnectCall_RejectsUnknownTargetAndMissingContext(t *testing.T) {
	t.Parallel()

	adapter := newAdapterFor(t, "https://finance.example.com", time.Second)

	input := processRequest()
	input["service"] = "finance.v1.UnknownService"

	_, execErr := adapter.Execute(context.Background(), &connector.ExecuteRequest{
		Input:    input,
		Metadata: map[string]string{"instance_id": testInstanceID, "execution_id": testExecutionID},
	})
	if execErr == nil || execErr.Code != "TARGET_NOT_CONFIGURED" {
		t.Errorf("unknown target error = %v, want TARGET_NOT_CONFIGURED", execErr)
	}

	noContext := processRequest()
	noContext["request"] = map[string]any{"proposal_id": "prop-1"}

	_, execErr = adapter.Execute(context.Background(), &connector.ExecuteRequest{
		Input:    noContext,
		Metadata: map[string]string{"instance_id": testInstanceID, "execution_id": testExecutionID},
	})
	if execErr == nil || execErr.Code != "MISSING_PROCESS_CONTEXT" {
		t.Errorf("missing ProcessContext error = %v, want MISSING_PROCESS_CONTEXT", execErr)
	}

	if err := adapter.Validate(&connector.ExecuteRequest{Input: input}); err == nil {
		t.Error("Validate() accepted an unconfigured target")
	}
}

func TestConnectCall_ConstructorRejectsIncompleteTarget(t *testing.T) {
	t.Parallel()

	_, err := NewConnectCallAdapter(ConnectTarget{Service: testService})
	if !errors.Is(err, ErrConnectTargetIncomplete) {
		t.Errorf("NewConnectCallAdapter() error = %v, want ErrConnectTargetIncomplete", err)
	}
}

func TestProtoFieldName(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		want string
		ok   bool
	}{
		"nextPeriod":         {want: "next_period", ok: true},
		"securityPolicyHash": {want: "security_policy_hash", ok: true},
		"state":              {ok: false},
		"already_snake":      {ok: false},
		"Upper":              {ok: false},
		"with-dash":          {ok: false},
	}

	for input, want := range cases {
		got, ok := protoFieldName(input)
		if ok != want.ok || (ok && got != want.want) {
			t.Errorf("protoFieldName(%q) = %q, %v; want %q, %v", input, got, ok, want.want, want.ok)
		}
	}
}
