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
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/pitabwire/util"

	"github.com/antinvestor/service-trustage/apps/default/service/models"
	"github.com/antinvestor/service-trustage/apps/default/service/repository"
	"github.com/antinvestor/service-trustage/pkg/telemetry"
)

// WebhookReceiveHandler handles inbound webhooks that trigger workflows.
// Single purpose: accept external webhook payloads and create workflow-triggering events.
type WebhookReceiveHandler struct {
	eventRepo   repository.EventLogRepository
	metrics     *telemetry.Metrics
	rateLimiter *RateLimiter
	outbox      *OutboxPublisher
}

// NewWebhookReceiveHandler creates a new WebhookReceiveHandler.
func NewWebhookReceiveHandler(
	eventRepo repository.EventLogRepository,
	metrics *telemetry.Metrics,
	rateLimiter *RateLimiter,
	outbox ...*OutboxPublisher,
) *WebhookReceiveHandler {
	h := &WebhookReceiveHandler{
		eventRepo:   eventRepo,
		metrics:     metrics,
		rateLimiter: rateLimiter,
	}
	if len(outbox) > 0 {
		h.outbox = outbox[0]
	}
	return h
}

// ReceiveWebhook handles POST /api/v1/webhooks/{webhook_id}.
// Creates an event with type "webhook.received" that trigger bindings can match.
func (h *WebhookReceiveHandler) ReceiveWebhook(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	log := util.Log(ctx)

	if !requireAuth(ctx, w) {
		return
	}

	// Rate limit per tenant.
	if h.rateLimiter != nil && !h.rateLimiter.Allow(ctx) {
		http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
		return
	}

	webhookID := r.PathValue("webhook_id")
	if webhookID == "" {
		http.Error(w, "webhook_id is required", http.StatusBadRequest)
		return
	}

	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, fmt.Sprintf("invalid JSON: %v", err), http.StatusBadRequest)
		return
	}

	// Build event payload with webhook metadata.
	payload := map[string]any{
		"webhook_id": webhookID,
		"body":       body,
		"headers":    extractHeaders(r),
	}

	payloadBytes, _ := json.Marshal(payload)

	// The Idempotency-Key header is optional. Without it every delivery is a
	// new event: the empty key is stored as NULL, which the partial unique
	// index on event_log ignores. A key is namespaced by webhook, so the
	// same sender key on another webhook, or on an event or form, is a
	// different event.
	idempotencyKey := webhookIdempotencyKey(webhookID, r.Header.Get("Idempotency-Key"))

	eventLog := &models.EventLog{
		EventType:      "webhook.received",
		Source:         "webhook:" + webhookID,
		IdempotencyKey: idempotencyKey,
		Payload:        string(payloadBytes),
	}

	if err := h.eventRepo.Create(ctx, eventLog); err != nil {
		// A redelivery with the same key loses the race on the unique index;
		// answer with the event that was stored first.
		if existing := h.findDuplicate(ctx, idempotencyKey, err); existing != nil {
			writeWebhookAccepted(w, existing.ID, webhookID, true)
			return
		}

		log.WithError(err).Error("failed to store webhook event", "webhook_id", webhookID)
		http.Error(w, "failed to process webhook", http.StatusInternalServerError)

		return
	}

	if h.outbox != nil {
		h.outbox.PublishAfterCreate(ctx, eventLog)
	}

	log.Debug("webhook received",
		"event_id", eventLog.ID,
		"webhook_id", webhookID,
	)

	writeWebhookAccepted(w, eventLog.ID, webhookID, false)
}

// webhookIdempotencyKey namespaces a sender's Idempotency-Key by webhook:
// "webhook:<webhook_id>:<key>". An absent key stays empty.
func webhookIdempotencyKey(webhookID, header string) string {
	key := strings.TrimSpace(header)
	if key == "" {
		return ""
	}
	return "webhook:" + webhookID + ":" + key
}

// findDuplicate returns the stored event when createErr is a unique-key
// violation on a non-empty idempotency key, and nil otherwise.
func (h *WebhookReceiveHandler) findDuplicate(
	ctx context.Context,
	idempotencyKey string,
	createErr error,
) *models.EventLog {
	if idempotencyKey == "" || !isDuplicateRecordError(createErr) {
		return nil
	}

	existing, err := h.eventRepo.FindByIdempotencyKey(ctx, idempotencyKey)
	if err != nil {
		return nil
	}

	return existing
}

func writeWebhookAccepted(w http.ResponseWriter, eventID, webhookID string, idempotent bool) {
	resp := map[string]any{
		"event_id":   eventID,
		"webhook_id": webhookID,
	}
	if idempotent {
		resp["idempotent"] = true
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(resp)
}

// extractHeaders captures select safe headers from the request for context.
func extractHeaders(r *http.Request) map[string]string {
	safeHeaders := []string{
		"Content-Type",
		"User-Agent",
		"X-Request-ID",
		"X-Webhook-Signature",
		"X-Webhook-Event",
	}

	headers := make(map[string]string)

	for _, h := range safeHeaders {
		if v := r.Header.Get(h); v != "" {
			headers[h] = v
		}
	}

	return headers
}
