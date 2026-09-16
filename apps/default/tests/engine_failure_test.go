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

package tests_test

import (
	"context"
	"encoding/json"

	"github.com/antinvestor/service-trustage/apps/default/service/business"
	"github.com/antinvestor/service-trustage/apps/default/service/models"
	"github.com/antinvestor/service-trustage/pkg/cryptoutil"
)

// processContractDSL mirrors a GFOS process contract: a connect.call whose
// failure must become a transition to a recording state, never a dead instance
// (GFOS_ARCHITECTURE §10.3).
const processContractDSL = `{
  "version": "1.2",
  "name": "process-contract",
  "steps": [
    {
      "id": "advance",
      "type": "call",
      "call": {
        "action": "connect.call",
        "input": {
          "service": "finance.v1.GovernanceService",
          "rpc": "AdvanceProposal",
          "request": {
            "process": {
              "instance_id": "{{ metadata.instance_id }}",
              "execution_id": "{{ metadata.execution_id }}",
              "workflow": "process-contract",
              "constitution_hash": "{{ payload.constitution_hash }}",
              "security_policy_hash": "{{ payload.security_policy_hash }}"
            },
            "proposal_id": "{{ payload.proposal_id }}"
          }
        }
      },
      "on_success": "done",
      "on_failure": "stalled"
    },
    {
      "id": "done",
      "type": "call",
      "call": {"action": "log.entry", "input": {"level": "info", "message": "advanced"}}
    },
    {
      "id": "stalled",
      "type": "call",
      "call": {
        "action": "log.entry",
        "input": {
          "level": "error",
          "message": "process stalled",
          "data": {"proposal_id": "{{ payload.proposal_id }}"}
        }
      }
    }
  ]
}`

// dispatchedExecution creates an instance, its first execution, and marks the
// execution dispatched with a known token, the way the dispatcher would.
func (s *DefaultServiceSuite) dispatchedExecution(
	tenantCtx context.Context,
	ctx context.Context,
	dslBlob, initialState string,
	payload json.RawMessage,
) (*models.WorkflowInstance, *models.WorkflowStateExecution, string) {
	s.T().Helper()

	def := s.createWorkflow(tenantCtx, dslBlob)

	instance := &models.WorkflowInstance{
		WorkflowName:    def.Name,
		WorkflowVersion: def.WorkflowVersion,
		CurrentState:    initialState,
		Status:          models.InstanceStatusRunning,
		Revision:        1,
	}
	s.Require().NoError(s.instanceRepo.Create(tenantCtx, instance))

	engine := s.stateEngine()
	_, err := engine.CreateInitialExecution(ctx, instance, payload)
	s.Require().NoError(err)

	exec, err := s.execRepo.GetLatestByInstance(ctx, instance.ID)
	s.Require().NoError(err)

	rawToken, err := cryptoutil.GenerateToken()
	s.Require().NoError(err)

	s.execRepo.Pool().DB(ctx, false).Exec(
		`UPDATE workflow_state_executions SET status = 'dispatched', execution_token = ? WHERE id = ?`,
		cryptoutil.HashToken(rawToken), exec.ID,
	)

	return instance, exec, rawToken
}

// TestStateEngine_ProcessCommandFailureTransitionsToStalled: a refused process
// command must move the instance to the contract's stalled state, which records
// the fact and ends. The instance keeps running until that state completes, and
// no domain transition is forced.
func (s *DefaultServiceSuite) TestStateEngine_ProcessCommandFailureTransitionsToStalled() {
	tenantCtx := s.tenantCtx()
	ctx := context.Background()

	payload := json.RawMessage(
		`{"proposal_id":"prop-1","constitution_hash":"0xc0","security_policy_hash":"0x5e"}`,
	)

	instance, exec, rawToken := s.dispatchedExecution(
		tenantCtx, ctx, processContractDSL, "advance", payload,
	)

	engine := s.stateEngine()
	s.Require().NoError(engine.Commit(ctx, &business.CommitRequest{
		ExecutionID:    exec.ID,
		ExecutionToken: rawToken,
		Error: &business.CommitError{
			Class:   "fatal",
			Code:    "FAILED_PRECONDITION",
			Message: "finance refused the transition",
		},
	}))

	updated, err := s.instanceRepo.GetByID(ctx, instance.ID)
	s.Require().NoError(err)
	s.Equal("stalled", updated.CurrentState, "the contract's on_failure branch must be taken")
	s.Equal(models.InstanceStatusRunning, updated.Status,
		"a process fault stalls the instance; it does not kill it")

	next, err := s.execRepo.GetLatestByInstance(ctx, instance.ID)
	s.Require().NoError(err)
	s.Equal("stalled", next.State)

	// The recording state still sees its pinned payload, plus the classified error.
	var nextInput map[string]any
	s.Require().NoError(json.Unmarshal([]byte(next.InputPayload), &nextInput))
	s.Equal("prop-1", nextInput["proposal_id"])

	failure, ok := nextInput["error"].(map[string]any)
	s.Require().True(ok, "the failure must be readable by the recording state")
	s.Equal("FAILED_PRECONDITION", failure["code"])
}

// TestStateEngine_FailureWithoutOnFailureStillFails guards the fallback: a step
// that declares no on_failure keeps the pre-existing behaviour.
func (s *DefaultServiceSuite) TestStateEngine_FailureWithoutOnFailureStillFails() {
	tenantCtx := s.tenantCtx()
	ctx := context.Background()

	instance, exec, rawToken := s.dispatchedExecution(
		tenantCtx, ctx, s.sampleDSL(), "log_step", json.RawMessage(`{"hello":"world"}`),
	)

	engine := s.stateEngine()
	s.Require().NoError(engine.Commit(ctx, &business.CommitRequest{
		ExecutionID:    exec.ID,
		ExecutionToken: rawToken,
		Error:          &business.CommitError{Class: "fatal", Code: "FAILED", Message: "boom"},
	}))

	updated, err := s.instanceRepo.GetByID(ctx, instance.ID)
	s.Require().NoError(err)
	s.NotEqual(models.InstanceStatusCompleted, updated.Status)

	failed, err := s.execRepo.GetByID(ctx, exec.ID)
	s.Require().NoError(err)
	s.Equal(models.ExecStatusFatal, failed.Status)
}
