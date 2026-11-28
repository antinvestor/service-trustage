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

// Package httpauth wires Frame's standard HTTP security chain for the plain
// net/http routes the trustage binaries expose next to their Connect APIs.
package httpauth

import (
	"net/http"

	"github.com/pitabwire/frame/v3/security"
	"github.com/pitabwire/frame/v3/security/authorizer"
	securityhttp "github.com/pitabwire/frame/v3/security/interceptors/httptor"
	"github.com/pitabwire/frame/v3/tenancy"
)

// Protect wraps next in the same chain Frame's Connect DefaultList applies:
// bearer-token authentication, tenancy claim binding, then the Plane 1
// tenancy access check. The tenancy check reads claims from the context, so
// it must never run without authentication in front of it.
func Protect(
	next http.Handler,
	authn security.Authenticator,
	checker *authorizer.TenancyAccessChecker,
) http.Handler {
	return securityhttp.AuthenticationMiddleware(
		tenancy.ClaimsMiddleware(
			securityhttp.TenancyAccessMiddleware(next, checker),
			nil,
		),
		authn,
	)
}
