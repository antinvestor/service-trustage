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

package handlers

import (
	"net/http"

	"github.com/pitabwire/frame/v3/security"
	"github.com/pitabwire/frame/v3/security/authorizer"

	"github.com/antinvestor/service-trustage/pkg/httpauth"
)

// IngressHTTPHandler serves the plain-HTTP form and webhook ingress routes.
// Neither has its own signature verification, so both require a bearer token
// and partition access exactly like the Connect APIs.
func IngressHTTPHandler(
	formHandler *FormHandler,
	webhookReceiveHandler *WebhookReceiveHandler,
	authn security.Authenticator,
	tenancyAccessChecker *authorizer.TenancyAccessChecker,
) http.Handler {
	protectedMux := http.NewServeMux()
	protectedMux.HandleFunc("POST /api/v1/forms/{form_id}/submit", formHandler.SubmitForm)
	protectedMux.HandleFunc("POST /api/v1/webhooks/{webhook_id}", webhookReceiveHandler.ReceiveWebhook)

	return httpauth.Protect(
		RequestIDMiddleware(LimitBodySize(protectedMux)),
		authn,
		tenancyAccessChecker,
	)
}
