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

package config

import "strings"

// ConnectCallTargetSpec is one configured connect.call destination.
type ConnectCallTargetSpec struct {
	// Service is the fully qualified proto service name.
	Service string
	// BaseURL is the root the service is reachable on.
	BaseURL string
}

// ParseConnectCallTargets reads the CONNECT_CALL_TARGETS form
// "<service>=<base url>,<service>=<base url>". Malformed entries are dropped:
// a target that cannot be reached is better absent, because a contract naming
// an unconfigured service then fails validation instead of calling an
// unintended endpoint.
func ParseConnectCallTargets(raw string) []ConnectCallTargetSpec {
	if strings.TrimSpace(raw) == "" {
		return nil
	}

	var specs []ConnectCallTargetSpec

	seen := map[string]bool{}

	for _, entry := range strings.Split(raw, ",") {
		service, baseURL, found := strings.Cut(strings.TrimSpace(entry), "=")
		if !found {
			continue
		}

		service = strings.TrimSpace(service)
		baseURL = strings.TrimSpace(baseURL)

		if service == "" || baseURL == "" || !strings.Contains(service, ".") || seen[service] {
			continue
		}

		seen[service] = true

		specs = append(specs, ConnectCallTargetSpec{Service: service, BaseURL: baseURL})
	}

	return specs
}
