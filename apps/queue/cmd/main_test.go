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

package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/pitabwire/frame/v3/security/authorizer"
	"github.com/stretchr/testify/require"

	"github.com/antinvestor/service-trustage/apps/queue/service/handlers"
	"github.com/antinvestor/service-trustage/pkg/httpauth/httpauthtest"
)

func newTestHTTPHandler(allow bool) (http.Handler, *httpauthtest.Authenticator) {
	authn := &httpauthtest.Authenticator{}
	checker := authorizer.NewTenancyAccessChecker(&httpauthtest.Authorizer{Allow: allow}, "tenancy_access")
	publicMux, protectedMux := setupRoutes(
		handlers.NewQueueDefinitionHandler(nil),
		handlers.NewQueueItemHandler(nil, nil),
		handlers.NewQueueCounterHandler(nil),
		handlers.NewQueueStatsHandler(nil),
		nil,
	)
	return newHTTPHandler(publicMux, protectedMux, authn, checker), authn
}

func TestHTTPHandler_AuthenticatesProtectedRoutes(t *testing.T) {
	routes := []struct{ method, path string }{
		{http.MethodPost, "/api/v1/queues"},
		{http.MethodGet, "/api/v1/queues"},
		{http.MethodPost, "/api/v1/queues/abc/items"},
		{http.MethodPost, "/api/v1/items/abc/cancel"},
		{http.MethodPost, "/api/v1/counters/abc/call-next"},
		{http.MethodGet, "/api/v1/queues/abc/stats"},
	}
	for _, rt := range routes {
		t.Run(rt.method+" "+rt.path, func(t *testing.T) {
			t.Run("no token is unauthenticated", func(t *testing.T) {
				h, authn := newTestHTTPHandler(true)
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, httptest.NewRequest(rt.method, rt.path, nil))

				require.Equal(t, http.StatusUnauthorized, rec.Code)
				require.NotContains(t, rec.Body.String(), authorizer.ErrInvalidSubject.Error())
				require.Zero(t, authn.Calls())
			})
			t.Run("valid service token reaches the tenancy check with claims", func(t *testing.T) {
				// Partition access denied so the request stops at the tenancy
				// check (handlers have no business layer in this test).
				h, authn := newTestHTTPHandler(false)
				req := httptest.NewRequest(rt.method, rt.path, nil)
				req.Header.Set("Authorization", "Bearer "+httpauthtest.ValidToken)
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)

				require.Equal(t, http.StatusForbidden, rec.Code, "body: %s", rec.Body.String())
				require.NotContains(t, rec.Body.String(), authorizer.ErrInvalidSubject.Error())
				require.Equal(t, 1, authn.Calls())
			})
		})
	}
}

func TestHTTPHandler_HealthzIsPublic(t *testing.T) {
	h, authn := newTestHTTPHandler(false)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))

	require.Equal(t, http.StatusOK, rec.Code)
	require.Zero(t, authn.Calls())
}
