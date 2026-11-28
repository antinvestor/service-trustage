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

//nolint:testpackage // exercises the webhook handler against the real migrated schema.
package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/pitabwire/frame/v3/datastore"
	datastoremanager "github.com/pitabwire/frame/v3/datastore/manager"
	"github.com/pitabwire/frame/v3/datastore/pool"
	"github.com/pitabwire/frame/v3/frametests"
	"github.com/pitabwire/frame/v3/frametests/definition"
	"github.com/pitabwire/frame/v3/frametests/deps/testpostgres"
	"github.com/pitabwire/frame/v3/security"
	"github.com/stretchr/testify/suite"

	"github.com/antinvestor/service-trustage/apps/default/service/repository"
	"github.com/antinvestor/service-trustage/pkg/telemetry"
)

// WebhookIdempotencySuite runs the webhook handler against a schema built by
// repository.Migrate, so the production unique index on event_log applies.
type WebhookIdempotencySuite struct {
	frametests.FrameBaseTestSuite

	dbPool    pool.Pool
	eventRepo repository.EventLogRepository
	auditRepo repository.AuditEventRepository
}

func TestWebhookIdempotencySuite(t *testing.T) {
	suite.Run(t, new(WebhookIdempotencySuite))
}

func (s *WebhookIdempotencySuite) SetupSuite() {
	s.InitResourceFunc = func(_ context.Context) []definition.TestResource {
		return []definition.TestResource{testpostgres.New()}
	}
	s.FrameBaseTestSuite.SetupSuite()

	ctx := context.Background()
	p := pool.NewPool(ctx)
	s.Require().NoError(p.AddConnection(ctx,
		pool.WithConnection(string(s.Resources()[0].GetDS(ctx)), false),
		pool.WithPreparedStatements(false),
	))
	s.dbPool = p

	mgr, err := datastoremanager.NewManager(ctx)
	s.Require().NoError(err)
	mgr.AddPool(ctx, datastore.DefaultPoolName, p)
	s.Require().NoError(repository.Migrate(ctx, mgr))

	s.eventRepo = repository.NewEventLogRepository(p)
	s.auditRepo = repository.NewAuditEventRepository(p)
}

func (s *WebhookIdempotencySuite) SetupTest() {
	s.Require().NoError(s.dbPool.DB(context.Background(), false).Exec("TRUNCATE event_log").Error)
}

func (s *WebhookIdempotencySuite) TearDownSuite() {
	if s.dbPool != nil {
		s.dbPool.Close(context.Background())
	}
	s.FrameBaseTestSuite.TearDownSuite()
}

func (s *WebhookIdempotencySuite) partitionCtx(partitionID string) context.Context {
	return s.scopeCtx(handlerTestTenantID, partitionID)
}

func (s *WebhookIdempotencySuite) scopeCtx(tenantID, partitionID string) context.Context {
	claims := &security.AuthenticationClaims{TenantID: tenantID, PartitionID: partitionID}
	claims.Subject = "webhook-sender"
	return claims.ClaimsToContext(context.Background())
}

type webhookCall struct {
	partition      string
	idempotencyKey string
	tenant         string // default handlerTestTenantID
	webhookID      string // default hook-1
}

func (s *WebhookIdempotencySuite) post(h *WebhookReceiveHandler, call webhookCall) (int, string) {
	if call.tenant == "" {
		call.tenant = handlerTestTenantID
	}
	if call.webhookID == "" {
		call.webhookID = "hook-1"
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/"+call.webhookID, strings.NewReader(`{"n":1}`))
	req.SetPathValue("webhook_id", call.webhookID)
	if call.idempotencyKey != "" {
		req.Header.Set("Idempotency-Key", call.idempotencyKey)
	}
	req = req.WithContext(s.scopeCtx(call.tenant, call.partition))
	w := httptest.NewRecorder()

	h.ReceiveWebhook(w, req)

	var body struct {
		EventID string `json:"event_id"`
	}
	if w.Code == http.StatusAccepted {
		s.Require().NoError(json.Unmarshal(w.Body.Bytes(), &body))
	}
	return w.Code, body.EventID
}

func (s *WebhookIdempotencySuite) countRows() int64 {
	var n int64
	s.Require().NoError(s.dbPool.DB(context.Background(), true).
		Raw("SELECT COUNT(*) FROM event_log").Scan(&n).Error)
	return n
}

func (s *WebhookIdempotencySuite) TestReceiveWebhook_Idempotency() {
	tests := []struct {
		name         string
		calls        []webhookCall
		wantRows     int64
		wantSameIDAs []int // per call: index of an earlier call that must return the same event_id, or -1
	}{
		{
			name: "two keyless webhooks in one partition are both accepted",
			calls: []webhookCall{
				{partition: "p1"},
				{partition: "p1"},
			},
			wantRows:     2,
			wantSameIDAs: []int{-1, -1},
		},
		{
			name: "three keyless webhooks across partitions are all accepted",
			calls: []webhookCall{
				{partition: "p1"},
				{partition: "p1"},
				{partition: "p2"},
			},
			wantRows:     3,
			wantSameIDAs: []int{-1, -1, -1},
		},
		{
			name: "duplicate keyed webhook is deduplicated to the first event",
			calls: []webhookCall{
				{partition: "p1", idempotencyKey: "key-a"},
				{partition: "p1", idempotencyKey: "key-a"},
			},
			wantRows:     1,
			wantSameIDAs: []int{-1, 0},
		},
		{
			name: "the same key on two webhooks is two events",
			calls: []webhookCall{
				{partition: "p1", idempotencyKey: "key-a", webhookID: "hook-1"},
				{partition: "p1", idempotencyKey: "key-a", webhookID: "hook-2"},
				{partition: "p1", idempotencyKey: "key-a", webhookID: "hook-1"},
			},
			wantRows:     2,
			wantSameIDAs: []int{-1, -1, 0},
		},
		{
			name: "the same key in two tenants is two events",
			calls: []webhookCall{
				{partition: "p1", idempotencyKey: "key-a", tenant: "tenant-a"},
				{partition: "p1", idempotencyKey: "key-a", tenant: "tenant-b"},
				{partition: "p1", idempotencyKey: "key-a", tenant: "tenant-b"},
			},
			wantRows:     2,
			wantSameIDAs: []int{-1, -1, 1},
		},
		{
			name: "distinct keys and keyless calls mix without conflict",
			calls: []webhookCall{
				{partition: "p1", idempotencyKey: "key-a"},
				{partition: "p1"},
				{partition: "p1", idempotencyKey: "key-b"},
				{partition: "p1"},
				{partition: "p1", idempotencyKey: "key-a"},
			},
			wantRows:     4,
			wantSameIDAs: []int{-1, -1, -1, -1, 0},
		},
	}

	for _, tc := range tests {
		s.Run(tc.name, func() {
			s.SetupTest()
			h := NewWebhookReceiveHandler(s.eventRepo, telemetry.NewMetrics(), nil)

			ids := make([]string, len(tc.calls))
			for i, call := range tc.calls {
				code, id := s.post(h, call)
				s.Require().Equal(http.StatusAccepted, code, "call %d (%+v)", i, call)
				s.Require().NotEmpty(id, "call %d must return an event_id", i)
				ids[i] = id
			}

			for i, same := range tc.wantSameIDAs {
				if same >= 0 {
					s.Equal(ids[same], ids[i], "call %d must return the event of call %d", i, same)
					continue
				}
				for j := range i {
					s.NotEqual(ids[j], ids[i], "call %d must create a new event, not reuse call %d", i, j)
				}
			}
			s.Equal(tc.wantRows, s.countRows())
		})
	}
}

func (s *WebhookIdempotencySuite) TestReceiveWebhook_KeylessStoresNullKey() {
	h := NewWebhookReceiveHandler(s.eventRepo, telemetry.NewMetrics(), nil)
	code, id := s.post(h, webhookCall{partition: "p1"})
	s.Require().Equal(http.StatusAccepted, code)

	var nullKeys int64
	s.Require().NoError(s.dbPool.DB(context.Background(), true).
		Raw("SELECT COUNT(*) FROM event_log WHERE id = ? AND idempotency_key IS NULL", id).
		Scan(&nullKeys).Error)
	s.Equal(int64(1), nullKeys, "an absent Idempotency-Key must be stored as NULL, not ''")
}

// A webhook key lives in its own namespace, so it never matches an event or
// form key of the same value.
func (s *WebhookIdempotencySuite) TestReceiveWebhook_KeyNamespacedByWebhook() {
	h := NewWebhookReceiveHandler(s.eventRepo, telemetry.NewMetrics(), nil)
	code, id := s.post(h, webhookCall{partition: "p1", idempotencyKey: "key-a", webhookID: "hook-9"})
	s.Require().Equal(http.StatusAccepted, code)

	var stored string
	s.Require().NoError(s.dbPool.DB(context.Background(), true).
		Raw("SELECT idempotency_key FROM event_log WHERE id = ?", id).Scan(&stored).Error)
	s.Equal("webhook:hook-9:key-a", stored)

	eventHandler := NewEventHandler(s.eventRepo, s.auditRepo, telemetry.NewMetrics(), nil)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/events",
		strings.NewReader(`{"event_type":"user.created","idempotency_key":"key-a","payload":{}}`))
	req = req.WithContext(s.partitionCtx("p1"))
	w := httptest.NewRecorder()
	eventHandler.IngestEvent(w, req)
	s.Require().Equal(http.StatusAccepted, w.Code)

	var body struct {
		EventID    string `json:"event_id"`
		Idempotent bool   `json:"idempotent"`
	}
	s.Require().NoError(json.Unmarshal(w.Body.Bytes(), &body))
	s.False(body.Idempotent, "an event with the same raw key is not a duplicate of the webhook")
	s.NotEqual(id, body.EventID)
	s.Equal(int64(2), s.countRows())
}

// The event and form pre-checks must not return another tenant's event.
func (s *WebhookIdempotencySuite) TestIngestPrechecks_ScopedToTenant() {
	eventHandler := NewEventHandler(s.eventRepo, s.auditRepo, telemetry.NewMetrics(), nil)
	formHandler := NewFormHandler(s.eventRepo, telemetry.NewMetrics(), nil)

	ingest := func(tenant string) string {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/events",
			strings.NewReader(`{"event_type":"user.created","idempotency_key":"shared","payload":{}}`))
		req = req.WithContext(s.scopeCtx(tenant, "p1"))
		w := httptest.NewRecorder()
		eventHandler.IngestEvent(w, req)
		s.Require().Equal(http.StatusAccepted, w.Code, w.Body.String())
		var body struct {
			EventID string `json:"event_id"`
		}
		s.Require().NoError(json.Unmarshal(w.Body.Bytes(), &body))
		return body.EventID
	}
	submit := func(tenant string) string {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/forms/f1/submit",
			strings.NewReader(`{"fields":{"a":"b"},"idempotency_key":"form-shared"}`))
		req.SetPathValue("form_id", "f1")
		req = req.WithContext(s.scopeCtx(tenant, "p1"))
		w := httptest.NewRecorder()
		formHandler.SubmitForm(w, req)
		s.Require().Equal(http.StatusAccepted, w.Code, w.Body.String())
		var body struct {
			SubmissionID string `json:"submission_id"`
		}
		s.Require().NoError(json.Unmarshal(w.Body.Bytes(), &body))
		return body.SubmissionID
	}

	a, b := ingest("tenant-a"), ingest("tenant-b")
	s.NotEqual(a, b, "tenant-b must not receive tenant-a's event")
	s.Equal(b, ingest("tenant-b"), "a retry in tenant-b is deduplicated")

	fa, fb := submit("tenant-a"), submit("tenant-b")
	s.NotEqual(fa, fb, "tenant-b must not receive tenant-a's form submission")
	s.Equal(int64(4), s.countRows())
}
