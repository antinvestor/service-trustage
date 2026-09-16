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

package dsl_test

import (
	"strings"
	"testing"

	"github.com/antinvestor/service-trustage/dsl"
)

// processContractDSL is the shape a GFOS process contract declares for a
// process command (GFOS_ARCHITECTURE §10.3).
const processContractDSL = `{
  "version": "1.2",
  "name": "proposal_lifecycle",
  "steps": [
    {
      "id": "created_open",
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
              "workflow": "proposal_lifecycle",
              "constitution_hash": "{{ payload.constitution_hash }}",
              "security_policy_hash": "{{ payload.security_policy_hash }}"
            },
            "proposal_id": "{{ payload.proposal_id }}"
          }
        },
        "output_var": "opened"
      },
      "on_success": [{"condition": "", "target": "stalled"}],
      "on_failure": "stalled"
    },
    {
      "id": "stalled",
      "type": "call",
      "call": {"action": "log.entry", "input": {"level": "error", "message": "stalled"}}
    }
  ]
}`

func parseProcessContract(t *testing.T, replacements ...string) *dsl.WorkflowSpec {
	t.Helper()

	doc := processContractDSL
	for i := 0; i+1 < len(replacements); i += 2 {
		doc = strings.Replace(doc, replacements[i], replacements[i+1], 1)
	}

	spec, err := dsl.Parse([]byte(doc))
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}

	return spec
}

func TestValidate_ProcessContractIsAccepted(t *testing.T) {
	t.Parallel()

	result := dsl.Validate(parseProcessContract(t))
	if !result.Valid() {
		t.Fatalf("valid process contract rejected: %v", result.Errors)
	}
}

func TestValidate_ConnectCallRequirements(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		replace []string
		want    string
	}{
		"missing service": {
			replace: []string{`"service": "finance.v1.GovernanceService",`, ``},
			want:    "input.service",
		},
		"unqualified service": {
			replace: []string{`"finance.v1.GovernanceService"`, `"GovernanceService"`},
			want:    "fully qualified",
		},
		"missing rpc": {
			replace: []string{`"rpc": "AdvanceProposal",`, ``},
			want:    "input.rpc",
		},
		"missing process context": {
			replace: []string{`"process": {`, `"not_process": {`},
			want:    "request.process",
		},
		"forged instance id": {
			replace: []string{`"{{ metadata.instance_id }}"`, `"{{ payload.instance_id }}"`},
			want:    "request.process.instance_id",
		},
		"forged execution id": {
			replace: []string{`"{{ metadata.execution_id }}"`, `"exec-1"`},
			want:    "request.process.execution_id",
		},
		"unpinned policy hash": {
			replace: []string{`"security_policy_hash": "{{ payload.security_policy_hash }}"`,
				`"security_policy_hash": "0xdeadbeef"`},
			want: "request.process.security_policy_hash",
		},
		"missing on_failure": {
			replace: []string{`"on_failure": "stalled"`, `"name": "no failure branch"`},
			want:    "on_failure",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			result := dsl.Validate(parseProcessContract(t, tc.replace...))
			if result.Valid() {
				t.Fatalf("expected a validation error mentioning %q", tc.want)
			}

			found := false

			for _, e := range result.Errors {
				if strings.Contains(e.Message, tc.want) {
					found = true
					break
				}
			}

			if !found {
				t.Errorf("errors %v do not mention %q", result.Errors, tc.want)
			}
		})
	}
}

func TestValidateWithOptions_UnknownConnectTarget(t *testing.T) {
	t.Parallel()

	spec := parseProcessContract(t)

	result := dsl.ValidateWithOptions(spec, dsl.ValidateOptions{
		KnownConnectTargets: []string{"finance.v1.SavingsService"},
	})
	if result.Valid() {
		t.Fatal("expected an unconfigured-target error")
	}

	result = dsl.ValidateWithOptions(spec, dsl.ValidateOptions{
		KnownConnectTargets: []string{"finance.v1.GovernanceService/AdvanceProposal"},
	})
	if !result.Valid() {
		t.Fatalf("configured target rejected: %v", result.Errors)
	}

	// No deployment context: the target name is only checked for shape.
	if result = dsl.ValidateWithOptions(spec, dsl.ValidateOptions{}); !result.Valid() {
		t.Fatalf("validation without targets failed: %v", result.Errors)
	}
}
