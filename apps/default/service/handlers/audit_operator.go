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
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/pitabwire/frame/v2/security"
	"github.com/pitabwire/util"

	"github.com/antinvestor/service-trustage/apps/default/service/models"
	"github.com/antinvestor/service-trustage/apps/default/service/repository"
)

// Audit classes, as defined in GFOS_ARCHITECTURE §10.4. Operator retries and
// other human actions against the engine are AUDIT_BEST_EFFORT: they are
// recorded, but an audit outage never blocks the engine. Process commands from
// finance and other service-to-service traffic are AUDIT_NOT_APPLICABLE.
const (
	AuditClassBestEffort    = "AUDIT_BEST_EFFORT"
	AuditClassNotApplicable = "AUDIT_NOT_APPLICABLE"
)

// auditWriteTimeout caps how long an audit write may hold an operator RPC.
// §10.4 pins the audit client at 2 s; best-effort classes must never turn an
// audit outage into engine latency.
const auditWriteTimeout = 2 * time.Second

// operatorAuditEventPrefix namespaces operator entries in the instance
// timeline, so a human action reads differently from an engine transition.
const operatorAuditEventPrefix = "operator."

// operatorProcedures are the human actions on a run: retry, resume, cancel,
// force a transition. Reads are not audited (§10.4 AUDIT_NOT_APPLICABLE).
//
//nolint:gochecknoglobals // static set of audited procedures
var operatorProcedures = map[string]string{
	"RetryInstance":   "retry_instance",
	"RetryExecution":  "retry_execution",
	"ResumeExecution": "resume_execution",
	"CancelInstance":  "cancel_instance",
	"ForceTransition": "force_transition",
}

// AuditEventAppender is the audit sink. It is the engine's own append-only
// timeline; operator entries land next to the state transitions they caused.
type AuditEventAppender interface {
	Append(ctx context.Context, event *models.WorkflowAuditEvent) error
}

// operatorAuditInterceptor records operator-initiated RPCs.
//
// It follows antinvestor/common's audit client conventions — enrichment on the
// request context, skip for internal-system callers, record after the handler
// returns with the outcome — while writing to trustage's own audit repository,
// which is the audit mechanism this service already owns. Switching the sink to
// the shared audit service is a change of AuditEventAppender, not of the
// interceptor.
type operatorAuditInterceptor struct {
	audit AuditEventAppender
}

// NewOperatorAuditInterceptor builds the interceptor. A nil appender disables
// recording rather than failing the engine.
func NewOperatorAuditInterceptor(audit AuditEventAppender) connect.Interceptor {
	return &operatorAuditInterceptor{audit: audit}
}

func (i *operatorAuditInterceptor) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		action, audited := operatorAction(ctx, req.Spec())
		if !audited {
			return next(ctx, req)
		}

		start := time.Now()
		resp, err := next(ctx, req)

		i.record(ctx, action, req, start, err)

		return resp, err
	}
}

func (i *operatorAuditInterceptor) WrapStreamingClient(
	next connect.StreamingClientFunc,
) connect.StreamingClientFunc {
	return next
}

func (i *operatorAuditInterceptor) WrapStreamingHandler(
	next connect.StreamingHandlerFunc,
) connect.StreamingHandlerFunc {
	return next
}

// operatorAction reports whether this call is a human action on a run.
func operatorAction(ctx context.Context, spec connect.Spec) (string, bool) {
	if spec.IsClient {
		return "", false
	}

	claims := security.ClaimsFromContext(ctx)
	if claims != nil && claims.IsInternalSystem() {
		// Service-to-service traffic is AUDIT_NOT_APPLICABLE (§10.4).
		return "", false
	}

	method := spec.Procedure
	if idx := strings.LastIndex(method, "/"); idx >= 0 {
		method = method[idx+1:]
	}

	action, ok := operatorProcedures[method]

	return action, ok
}

// record writes the entry best-effort: a failure is logged and dropped, never
// returned to the caller and never allowed to outlive auditWriteTimeout.
func (i *operatorAuditInterceptor) record(
	ctx context.Context,
	action string,
	req connect.AnyRequest,
	start time.Time,
	callErr error,
) {
	log := util.Log(ctx)

	if i.audit == nil {
		log.Debug("operator action not audited: no audit sink configured", "action", action)

		return
	}

	instanceID, executionID := runTargetOf(req.Any())

	outcome := "COMPLETED"
	errorMessage := ""

	if callErr != nil {
		outcome = "FAILED"
		errorMessage = connect.CodeOf(callErr).String()
	}

	payload := map[string]any{
		"audit_class":  AuditClassBestEffort,
		"procedure":    req.Spec().Procedure,
		"outcome":      outcome,
		"duration_ms":  time.Since(start).Milliseconds(),
		"actor":        actorOf(ctx),
		"ip_address":   clientIP(req.Header()),
		"user_agent":   req.Header().Get("User-Agent"),
		"execution_id": executionID,
	}

	if errorMessage != "" {
		payload["error_code"] = errorMessage
	}

	encoded, err := json.Marshal(payload)
	if err != nil {
		log.WithError(err).Warn("operator audit payload could not be encoded", "action", action)

		return
	}

	// Detach from the request context so a client disconnect does not drop the
	// entry, and bound the write so an audit outage cannot stall the engine.
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), auditWriteTimeout)
	defer cancel()

	entry := &models.WorkflowAuditEvent{
		InstanceID:  instanceID,
		ExecutionID: executionID,
		EventType:   operatorAuditEventPrefix + action,
		Payload:     string(encoded),
	}

	if appendErr := i.audit.Append(writeCtx, entry); appendErr != nil {
		log.WithError(appendErr).Warn("operator audit entry dropped (best effort)",
			"action", action,
			"instance_id", instanceID,
		)
	}
}

// runTargetOf pulls the run identifiers off the request without depending on a
// concrete message type, so a new operator RPC is audited as soon as it is
// listed in operatorProcedures.
func runTargetOf(msg any) (string, string) {
	var instanceID, executionID string

	if getter, ok := msg.(interface{ GetInstanceId() string }); ok {
		instanceID = getter.GetInstanceId()
	}

	if getter, ok := msg.(interface{ GetExecutionId() string }); ok {
		executionID = getter.GetExecutionId()
	}

	return instanceID, executionID
}

func actorOf(ctx context.Context) string {
	claims := security.ClaimsFromContext(ctx)
	if claims == nil {
		return ""
	}

	return claims.Subject
}

func clientIP(header interface{ Get(string) string }) string {
	if forwarded := header.Get("X-Forwarded-For"); forwarded != "" {
		if ip, _, found := strings.Cut(forwarded, ","); found {
			return strings.TrimSpace(ip)
		}

		return strings.TrimSpace(forwarded)
	}

	return header.Get("X-Real-Ip")
}

// AuditClassForProcedure reports the audit class of a procedure, so the class
// is stated in one place (§10.4).
func AuditClassForProcedure(procedure string) string {
	method := procedure
	if idx := strings.LastIndex(method, "/"); idx >= 0 {
		method = method[idx+1:]
	}

	if _, ok := operatorProcedures[method]; ok {
		return AuditClassBestEffort
	}

	return AuditClassNotApplicable
}

var _ AuditEventAppender = (repository.AuditEventRepository)(nil)
