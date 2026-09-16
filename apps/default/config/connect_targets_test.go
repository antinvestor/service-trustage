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

package config_test

import (
	"testing"

	"github.com/antinvestor/service-trustage/apps/default/config"
)

func TestParseConnectCallTargets(t *testing.T) {
	t.Parallel()

	raw := "finance.v1.GovernanceService=https://finance.internal, " +
		"finance.v1.SavingsService=https://finance.internal," +
		"finance.v1.GovernanceService=https://impostor.example," + // duplicate: first wins
		"NoDotService=https://x.example," + // not fully qualified
		"missing-equals," +
		"finance.v1.Empty="

	got := config.ParseConnectCallTargets(raw)

	if len(got) != 2 {
		t.Fatalf("targets = %+v, want 2 entries", got)
	}

	if got[0].Service != "finance.v1.GovernanceService" || got[0].BaseURL != "https://finance.internal" {
		t.Errorf("first target = %+v", got[0])
	}

	if got[1].Service != "finance.v1.SavingsService" {
		t.Errorf("second target = %+v", got[1])
	}

	if empty := config.ParseConnectCallTargets("  "); empty != nil {
		t.Errorf("empty configuration = %+v, want nil", empty)
	}
}
