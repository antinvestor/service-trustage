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

package httpauth_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/pitabwire/frame/v3/security"
	"github.com/pitabwire/frame/v3/security/authorizer"
	"github.com/stretchr/testify/require"

	"github.com/antinvestor/service-trustage/pkg/httpauth"
	"github.com/antinvestor/service-trustage/pkg/httpauth/httpauthtest"
)

func TestProtect(t *testing.T) {
	tests := []struct {
		name          string
		authorization string
		allow         bool
		wantStatus    int
		wantHandler   bool
		wantKetoCheck bool
	}{
		{
			name:       "missing bearer token is rejected before tenancy check",
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:          "non-bearer scheme is rejected",
			authorization: "Basic dXNlcjpwYXNz",
			wantStatus:    http.StatusUnauthorized,
		},
		{
			name:          "invalid token is rejected",
			authorization: "Bearer not-a-real-token",
			wantStatus:    http.StatusForbidden,
		},
		{
			name:          "valid token without partition access is denied by tenancy check",
			authorization: "Bearer " + httpauthtest.ValidToken,
			allow:         false,
			wantStatus:    http.StatusForbidden,
			wantKetoCheck: true,
		},
		{
			name:          "valid token with partition access reaches handler with claims",
			authorization: "Bearer " + httpauthtest.ValidToken,
			allow:         true,
			wantStatus:    http.StatusOK,
			wantHandler:   true,
			wantKetoCheck: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			authn := &httpauthtest.Authenticator{}
			authz := &httpauthtest.Authorizer{Allow: tc.allow}
			checker := authorizer.NewTenancyAccessChecker(authz, "tenancy_access")

			var gotClaims *security.AuthenticationClaims
			handlerCalled := false
			next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				handlerCalled = true
				gotClaims = security.ClaimsFromContext(r.Context())
				w.WriteHeader(http.StatusOK)
			})

			req := httptest.NewRequest(http.MethodPost, "/api/v1/queues", nil)
			if tc.authorization != "" {
				req.Header.Set("Authorization", tc.authorization)
			}
			rec := httptest.NewRecorder()

			httpauth.Protect(next, authn, checker).ServeHTTP(rec, req)

			require.Equal(t, tc.wantStatus, rec.Code, "body: %s", rec.Body.String())
			require.Equal(t, tc.wantHandler, handlerCalled)
			require.Equal(t, tc.wantKetoCheck, len(authz.Checks()) > 0,
				"tenancy check must only run on an authenticated request")
			if tc.wantHandler {
				require.NotNil(t, gotClaims)
				require.Equal(t, httpauthtest.ProfileID, gotClaims.GetProfileID())
				require.Equal(t, httpauthtest.TenantID, gotClaims.GetTenantID())
				require.Equal(t, httpauthtest.PartitionID, gotClaims.GetPartitionID())
			}
		})
	}
}

// TestProtect_ServiceTokenNotRejectedAsInvalidSubject reproduces the live
// failure: a valid service token used to reach the tenancy check with no
// claims in context and fail with "invalid subject reference".
func TestProtect_ServiceTokenNotRejectedAsInvalidSubject(t *testing.T) {
	checker := authorizer.NewTenancyAccessChecker(&httpauthtest.Authorizer{Allow: true}, "tenancy_access")
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })

	req := httptest.NewRequest(http.MethodGet, "/api/v1/form-definitions", nil)
	req.Header.Set("Authorization", "Bearer "+httpauthtest.ValidToken)
	rec := httptest.NewRecorder()

	httpauth.Protect(next, &httpauthtest.Authenticator{}, checker).ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.NotContains(t, rec.Body.String(), authorizer.ErrInvalidSubject.Error())
}
