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
	"encoding/json"
	"errors"
	"fmt"

	"github.com/pitabwire/util"
	"go.opentelemetry.io/otel/attribute"

	"github.com/antinvestor/service-trustage/apps/default/service/models"
	"github.com/antinvestor/service-trustage/apps/default/service/repository"
	"github.com/antinvestor/service-trustage/dsl"
	"github.com/antinvestor/service-trustage/pkg/cryptoutil"
	"github.com/antinvestor/service-trustage/pkg/events"
	"github.com/antinvestor/service-trustage/pkg/telemetry"
)

// commitFailureTransition routes a terminal step failure to the step's declared
// on_failure target instead of killing the instance.
//
// A process-layer contract (GFOS_ARCHITECTURE §10.3) must be able to treat a
// failed process command as a fact: "a trustage fault can delay or stall a
// process; it cannot make finance accept an invalid transition". Contracts
// therefore give every connect.call an on_failure state that records the fault
// and ends. Without this the instance would simply die in `fatal` and the
// contract's stalled state would never run.
//
// Returns handled=true when the failure became a transition. When the step
// declares no on_failure, or the target cannot be resolved, it returns false
// and the caller fails the execution as before.
func (e *stateEngine) commitFailureTransition(
	ctx context.Context,
	req *CommitRequest,
	exec *models.WorkflowStateExecution,
	instance *models.WorkflowInstance,
) (bool, error) {
	log := util.Log(ctx)

	spec, err := e.loadSpec(ctx, instance.WorkflowName, instance.WorkflowVersion)
	if err != nil {
		log.WithError(err).Warn("on_failure: could not load spec", "execution_id", req.ExecutionID)

		return false, nil
	}

	step := dsl.FindStep(spec, exec.State)
	if step == nil || step.OnFailure.IsEmpty() {
		return false, nil
	}

	target, err := resolveFailureTarget(step, req.Error)
	if err != nil {
		log.WithError(err).Warn("on_failure: could not resolve target",
			"execution_id", req.ExecutionID, "state", exec.State)

		return false, nil
	}

	nextStep := dsl.FindStep(spec, target)
	if target == "" || nextStep == nil {
		return false, nil
	}

	nextInput, err := failureInputPayload(exec, req.Error)
	if err != nil {
		return false, err
	}

	nextInputSchemaHash, err := e.validateNextInput(ctx, instance, nextStep, nextInput)
	if err != nil {
		return false, err
	}

	errorPayload, _ := json.Marshal(req.Error)

	commitReq := &repository.CommitExecutionRequest{
		Execution:           exec,
		Instance:            instance,
		TokenHash:           cryptoutil.HashToken(req.ExecutionToken),
		VerifyToken:         true,
		OutputPayload:       string(errorPayload),
		ExpectedStatus:      models.ExecStatusDispatched,
		NextState:           nextStep.ID,
		NextInputPayload:    string(nextInput),
		NextInputSchemaHash: nextInputSchemaHash,
	}

	if txErr := e.runtimeRepo.CommitExecution(ctx, commitReq); txErr != nil {
		if errors.Is(txErr, repository.ErrInvalidExecutionToken) {
			return true, fmt.Errorf("%w: %w", ErrInvalidToken, txErr)
		}

		if errors.Is(txErr, repository.ErrStaleMutation) {
			return true, ErrStaleExecution
		}

		return true, txErr
	}

	e.metrics.TransitionsTotal.Add(ctx, 1,
		attribute.String(telemetry.AttrFromState, exec.State),
		attribute.String(telemetry.AttrToState, nextStep.ID),
	)

	_ = e.auditRepo.Append(ctx, &models.WorkflowAuditEvent{
		InstanceID:  exec.InstanceID,
		ExecutionID: req.ExecutionID,
		EventType:   events.EventStateFailed,
		State:       exec.State,
		FromState:   exec.State,
		ToState:     nextStep.ID,
		TraceID:     exec.TraceID,
		Payload:     string(errorPayload),
	})

	log.Info("execution failed into on_failure transition",
		"execution_id", req.ExecutionID,
		"state", exec.State,
		"next_state", nextStep.ID,
		"error_class", req.Error.Class,
		"error_code", req.Error.Code,
	)

	return true, nil
}

// resolveFailureTarget picks the on_failure target. Conditional targets are
// evaluated over the same shape success transitions use, with the classified
// error as `output`, so a contract can branch on error class or code.
func resolveFailureTarget(step *dsl.StepSpec, commitErr *CommitError) (string, error) {
	if step.OnFailure.Static != "" {
		return step.OnFailure.Static, nil
	}

	vars := map[string]any{
		"output": map[string]any{
			"error": map[string]any{
				"class":   commitErr.Class,
				"code":    commitErr.Code,
				"message": commitErr.Message,
			},
		},
	}

	env, err := dsl.NewExpressionEnv()
	if err != nil {
		return "", fmt.Errorf("create CEL env: %w", err)
	}

	for _, candidate := range step.OnFailure.Conditional {
		if candidate.Condition == "" {
			return candidate.Target, nil
		}

		ast, compileErr := dsl.CompileExpression(env, candidate.Condition)
		if compileErr != nil {
			return "", fmt.Errorf("compile on_failure condition: %w", compileErr)
		}

		matched, evalErr := dsl.EvaluateCondition(env, ast, vars)
		if evalErr != nil {
			return "", fmt.Errorf("evaluate on_failure condition: %w", evalErr)
		}

		if matched {
			return candidate.Target, nil
		}
	}

	return "", nil
}

// failureInputPayload carries the failing step's input forward and adds the
// classified error, so the recording state can still read its pinned payload.
func failureInputPayload(
	exec *models.WorkflowStateExecution,
	commitErr *CommitError,
) (json.RawMessage, error) {
	payload := map[string]any{}

	if current := executionInputPayload(exec); len(current) > 0 {
		if err := json.Unmarshal(current, &payload); err != nil {
			payload = map[string]any{}
		}
	}

	payload["error"] = map[string]any{
		"class":   commitErr.Class,
		"code":    commitErr.Code,
		"message": commitErr.Message,
	}

	out, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal on_failure input: %w", err)
	}

	return out, nil
}
