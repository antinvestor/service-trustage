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

// Package httpauthtest provides deterministic stand-ins for the JWT verifier
// and Keto so HTTP security wiring can be exercised without an identity stack.
package httpauthtest

import (
	"context"
	"errors"
	"sync"

	"github.com/pitabwire/frame/v3/security"
)

// Fixed identity bound by Authenticator for ValidToken.
const (
	ValidToken  = "valid-service-token"
	TenantID    = "tenant-a"
	PartitionID = "partition-a"
	ProfileID   = "profile-a"
)

// ErrInvalidToken is returned for any token other than ValidToken.
var ErrInvalidToken = errors.New("token signature invalid")

// Authenticator accepts ValidToken and binds an internal service account's
// claims, as Frame's JWT authenticator does for a client_credentials token.
type Authenticator struct {
	mu    sync.Mutex
	calls int
}

// Authenticate implements security.Authenticator.
func (a *Authenticator) Authenticate(
	ctx context.Context,
	jwtToken string,
	_ ...security.AuthOption,
) (context.Context, error) {
	a.mu.Lock()
	a.calls++
	a.mu.Unlock()

	if jwtToken != ValidToken {
		return ctx, ErrInvalidToken
	}
	claims := &security.AuthenticationClaims{
		TenantID:    TenantID,
		PartitionID: PartitionID,
		ProfileID:   ProfileID,
		Roles:       []string{"internal"},
	}
	claims.Subject = ProfileID
	return claims.ClaimsToContext(ctx), nil
}

// Calls reports how many tokens were presented for verification.
func (a *Authenticator) Calls() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.calls
}

// Authorizer answers every Check with Allow and records the requests.
// Methods other than Check, WriteTuple and ListRelations are not implemented.
type Authorizer struct {
	security.Authorizer

	Allow bool

	mu     sync.Mutex
	checks []security.CheckRequest
}

// Check implements security.Authorizer.
func (a *Authorizer) Check(_ context.Context, req security.CheckRequest) (security.CheckResult, error) {
	a.mu.Lock()
	a.checks = append(a.checks, req)
	a.mu.Unlock()
	return security.CheckResult{Allowed: a.Allow}, nil
}

// WriteTuple accepts the tenancy checker's self-heal write without effect.
func (a *Authorizer) WriteTuple(context.Context, security.RelationTuple) error {
	return nil
}

// ListRelations reports the member tuple the tenancy service writes for the
// registered partition TenantID/PartitionID, which Frame's tenancy checker
// requires before it self-heals an internal caller's access. Any other
// object has no relations.
func (a *Authorizer) ListRelations(_ context.Context, object security.ObjectRef) ([]security.RelationTuple, error) {
	if object.ID != TenantID+"/"+PartitionID {
		return nil, nil
	}
	return []security.RelationTuple{{Object: object, Relation: "member"}}, nil
}

// Checks returns the recorded check requests.
func (a *Authorizer) Checks() []security.CheckRequest {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]security.CheckRequest(nil), a.checks...)
}
