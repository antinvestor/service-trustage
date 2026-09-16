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

package models

import "github.com/pitabwire/frame/v2/data"

// TenantRetentionPolicy overrides the deployment's global retention for one
// tenant.
//
// Retention is a tenant-level decision, not a deployment-level one: GFOS keeps
// process runs for 400 days (GFOS_ARCHITECTURE D-Q7) while other tenants on the
// same engine have no reason to keep that much process detail. A zero value
// means "inherit the global default" so a policy row can override one dimension
// without pinning the other.
type TenantRetentionPolicy struct { //nolint:recvcheck // TableName() must be value receiver for GORM
	data.BaseModel `gorm:"embedded"`

	// InstanceRetentionHours is how long terminal workflow instances are kept.
	InstanceRetentionHours int `gorm:"column:instance_retention_hours;not null;default:0"`

	// TimelineRetentionHours is how long timeline (audit) entries are kept.
	TimelineRetentionHours int `gorm:"column:timeline_retention_hours;not null;default:0"`

	// Reason records why this tenant differs, for the operator reading it later.
	Reason string `gorm:"column:reason"`
}

// TableName returns the database table name.
func (TenantRetentionPolicy) TableName() string {
	return "tenant_retention_policies"
}

// InstanceRetention returns the effective instance retention in hours, falling
// back to the global default when this tenant does not override it.
func (p *TenantRetentionPolicy) InstanceRetention(globalHours int) int {
	if p == nil || p.InstanceRetentionHours <= 0 {
		return globalHours
	}

	return p.InstanceRetentionHours
}

// TimelineRetention returns the effective timeline retention in hours, falling
// back to the global default when this tenant does not override it.
func (p *TenantRetentionPolicy) TimelineRetention(globalHours int) int {
	if p == nil || p.TimelineRetentionHours <= 0 {
		return globalHours
	}

	return p.TimelineRetentionHours
}
