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

import (
	"github.com/pitabwire/frame/v3/data"
	"github.com/pitabwire/frame/v3/tenancy"
)

// ConnectRoute maps a proto package prefix to the base URL connect.call
// steps use to reach the service that serves it. Calling services register
// their own route during setup; the first registrant (Owner, the service
// account's subject) owns the prefix.
//
// Routes are platform-wide, not tenant data: connect.call resolves the
// same route whichever tenant's workflow runs it. The table is therefore
// unscoped (no RLS); TenantID/PartitionID only record who registered it.
type ConnectRoute struct {
	data.BaseModel         `gorm:"embedded"`
	tenancy.UnscopedMarker `gorm:"-"`

	Prefix  string `gorm:"column:prefix;not null"`
	BaseURL string `gorm:"column:base_url;not null"`
	Owner   string `gorm:"column:owner;not null"`
}

// TableName returns the database table name.
func (ConnectRoute) TableName() string {
	return "connect_routes"
}
