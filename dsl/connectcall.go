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

package dsl

import (
	"fmt"
	"strings"
)

// ActionConnectCall is the adapter type a step uses to invoke a unary Connect
// RPC on a configured service.
const ActionConnectCall = "connect.call"

// Template references the engine substitutes from execution metadata. They are
// the only source of the instance and execution a process command may claim.
const (
	MetadataInstanceIDTemplate  = "{{ metadata.instance_id }}"
	MetadataExecutionIDTemplate = "{{ metadata.execution_id }}"
)

// ValidateOptions carries facts the validator cannot derive from the document.
type ValidateOptions struct {
	// KnownConnectTargets lists the "<service>/<rpc>" or "<service>" entries the
	// deployment can actually reach. When empty the target name is only checked
	// for shape, so a parse in a context without a connector registry still
	// works.
	KnownConnectTargets []string
}

// ValidateWithOptions runs full static validation with deployment context.
func ValidateWithOptions(spec *WorkflowSpec, opts ValidateOptions) *ValidationResult {
	result := Validate(spec)

	validateConnectTargets(spec, opts.KnownConnectTargets, result)

	return result
}

// validateConnectCalls enforces the process-layer contract on every
// connect.call step: it must name a target, and it must carry the
// ProcessContext the callee requires (instance_id / execution_id from engine
// metadata, the workflow name, and the policy hashes pinned at instance start).
//
// A step that gets this wrong must fail at parse time, never at run time: a
// process command without a valid ProcessContext is rejected by the callee, and
// discovering that mid-instance turns a contract bug into a stalled process.
func validateConnectCalls(spec *WorkflowSpec, result *ValidationResult) {
	for _, step := range CollectAllSteps(spec) {
		if step.Type != StepTypeCall || step.Call == nil || step.Call.Action != ActionConnectCall {
			continue
		}

		validateConnectCallStep(step, result)
	}
}

func validateConnectCallStep(step *StepSpec, result *ValidationResult) {
	service, _ := step.Call.Input["service"].(string)
	rpc, _ := step.Call.Input["rpc"].(string)

	switch {
	case service == "":
		result.AddErrorWithStep(ErrMissingRequired, step.ID, "connect.call requires input.service")
	case !strings.Contains(service, "."):
		result.AddErrorWithStep(ErrInvalidReference, step.ID,
			fmt.Sprintf("connect.call service %q must be a fully qualified proto service name", service))
	}

	if rpc == "" {
		result.AddErrorWithStep(ErrMissingRequired, step.ID, "connect.call requires input.rpc")
	}

	request, ok := step.Call.Input["request"].(map[string]any)
	if !ok {
		result.AddErrorWithStep(ErrMissingRequired, step.ID, "connect.call requires input.request")
		return
	}

	process, ok := request["process"].(map[string]any)
	if !ok {
		result.AddErrorWithStep(ErrMissingRequired, step.ID,
			"connect.call requires request.process (ProcessContext)")

		return
	}

	validateProcessContext(step, process, result)

	if step.OnFailure.IsEmpty() {
		result.AddErrorWithStep(ErrMissingRequired, step.ID,
			"connect.call requires on_failure so a fault becomes a transition instead of a dead instance")
	}
}

func validateProcessContext(step *StepSpec, process map[string]any, result *ValidationResult) {
	required := []struct {
		field string
		want  string
	}{
		{field: "instance_id", want: MetadataInstanceIDTemplate},
		{field: "execution_id", want: MetadataExecutionIDTemplate},
	}

	for _, r := range required {
		got, _ := process[r.field].(string)
		if normaliseTemplate(got) != r.want {
			result.AddErrorWithStep(ErrInvalidReference, step.ID,
				fmt.Sprintf("request.process.%s must be %q, got %q", r.field, r.want, got))
		}
	}

	if workflow, _ := process["workflow"].(string); workflow == "" {
		result.AddErrorWithStep(ErrMissingRequired, step.ID,
			"request.process.workflow is required")
	}

	// The hashes pinned at instance start must be forwarded from the payload,
	// never re-read or hard-coded (P10).
	for _, hash := range []string{"constitution_hash", "security_policy_hash"} {
		got, _ := process[hash].(string)
		if got == "" {
			result.AddErrorWithStep(ErrMissingRequired, step.ID,
				fmt.Sprintf("request.process.%s is required (pinned at instance start)", hash))

			continue
		}

		if !strings.Contains(got, "payload.") {
			result.AddErrorWithStep(ErrInvalidReference, step.ID,
				fmt.Sprintf("request.process.%s must forward a pinned payload value, got %q", hash, got))
		}
	}
}

// normaliseTemplate collapses "{{x}}" and "{{  x  }}" to the canonical form.
func normaliseTemplate(s string) string {
	vars := ExtractTemplateVars(s)
	if len(vars) != 1 || !strings.HasPrefix(strings.TrimSpace(s), "{{") {
		return s
	}

	return "{{ " + vars[0] + " }}"
}

// validateConnectTargets checks each connect.call against the targets the
// deployment actually has wired in.
func validateConnectTargets(spec *WorkflowSpec, known []string, result *ValidationResult) {
	if len(known) == 0 {
		return
	}

	services := make(map[string]bool, len(known))
	procedures := make(map[string]bool, len(known))

	for _, k := range known {
		if service, _, found := strings.Cut(k, "/"); found {
			procedures[k] = true
			services[service] = true

			continue
		}

		services[k] = true
	}

	for _, step := range CollectAllSteps(spec) {
		if step.Type != StepTypeCall || step.Call == nil || step.Call.Action != ActionConnectCall {
			continue
		}

		service, _ := step.Call.Input["service"].(string)
		rpc, _ := step.Call.Input["rpc"].(string)

		if len(procedures) > 0 && procedures[service+"/"+rpc] {
			continue
		}

		if services[service] {
			continue
		}

		result.AddErrorWithStep(ErrInvalidReference, step.ID,
			fmt.Sprintf("connect.call target %q is not configured on this deployment", service+"/"+rpc))
	}
}
