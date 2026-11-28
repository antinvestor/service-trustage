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

package handlers_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/pitabwire/frame/v3/security/authorizer"
	"github.com/stretchr/testify/require"

	"github.com/antinvestor/service-trustage/apps/default/service/handlers"
	"github.com/antinvestor/service-trustage/pkg/httpauth/httpauthtest"
)

func TestIngressHTTPHandler_RequiresAuthentication(t *testing.T) {
	paths := []string{
		"/api/v1/forms/form-1/submit",
		"/api/v1/webhooks/hook-1",
	}
	for _, path := range paths {
		t.Run(path, func(t *testing.T) {
			newHandler := func(allow bool) (http.Handler, *httpauthtest.Authenticator) {
				authn := &httpauthtest.Authenticator{}
				checker := authorizer.NewTenancyAccessChecker(&httpauthtest.Authorizer{Allow: allow}, "tenancy_access")
				return handlers.IngressHTTPHandler(
					handlers.NewFormHandler(nil, nil, nil),
					handlers.NewWebhookReceiveHandler(nil, nil, nil),
					authn,
					checker,
				), authn
			}

			t.Run("no token is unauthenticated", func(t *testing.T) {
				h, authn := newHandler(true)
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`)))

				require.Equal(t, http.StatusUnauthorized, rec.Code)
				require.NotContains(t, rec.Body.String(), authorizer.ErrInvalidSubject.Error())
				require.Zero(t, authn.Calls())
			})

			t.Run("invalid token is rejected", func(t *testing.T) {
				h, _ := newHandler(true)
				req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
				req.Header.Set("Authorization", "Bearer forged")
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)

				require.Equal(t, http.StatusForbidden, rec.Code)
			})

			t.Run("valid service token reaches the tenancy check with claims", func(t *testing.T) {
				h, authn := newHandler(false)
				req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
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
