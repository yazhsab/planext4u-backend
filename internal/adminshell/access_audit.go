package adminshell

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/adminpolicy"
	"github.com/yazhsab/planext4u-backend/internal/audit"
)

const accessAuditTimeout = time.Second

type accessAuditRecorder interface {
	Record(context.Context, audit.Principal, audit.RecordRequest) (audit.Entry, error)
}

type accessAuditKey struct{}

type accessAuditRequest struct {
	recorder                 accessAuditRecorder
	logger                   *slog.Logger
	tenant, country, subject string
	occurredAt               time.Time
	requirement              adminpolicy.Requirement
}

func (h *Handler) bindAccessAudit(r *http.Request, p Principal) {
	if h.accessAudit == nil {
		return
	}
	record := &accessAuditRequest{recorder: h.accessAudit, logger: h.logger,
		tenant: p.TenantID, country: p.SelectedCountry, subject: p.SubjectID, occurredAt: h.clock()}
	*r = *r.WithContext(context.WithValue(r.Context(), accessAuditKey{}, record))
}

func bindOperationAudit(r *http.Request, command adminops.Command) {
	if record, ok := r.Context().Value(accessAuditKey{}).(*accessAuditRequest); ok {
		if requirement, known := adminpolicy.CommandRequirement(command, false); known {
			record.requirement = requirement
		}
	}
}

func auditDeniedAccess(r *http.Request, code string) string {
	record, ok := r.Context().Value(accessAuditKey{}).(*accessAuditRequest)
	if !ok {
		return ""
	}
	// Use a server-created receipt identifier instead of any request header,
	// and use only the registered pattern, which has no path parameter values.
	correlation := uuid.NewString()
	section := record.requirement.Section
	if section == "" {
		section = "ADMIN_API"
	}
	details := map[string]any{"route_pattern": r.Pattern}
	if len(record.requirement.Actions) != 0 {
		details["required_actions"] = strings.Join(record.requirement.Actions, ",")
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), accessAuditTimeout)
	defer cancel()
	_, err := record.recorder.Record(ctx, audit.Principal{TenantID: record.tenant, SubjectID: record.subject,
		Capabilities: map[string]bool{"audit.write": true}}, audit.RecordRequest{
		Country: record.country, Actor: audit.Actor{SubjectID: record.subject, ActorType: "USER"},
		Action: "admin.access.denied", Target: audit.Target{Type: "ADMIN_ACCESS", ID: section}, Outcome: audit.OutcomeDenied,
		ReasonCode: code, CorrelationID: correlation, OccurredAt: record.occurredAt, After: details,
	})
	if err != nil {
		record.logger.WarnContext(ctx, "administrator access denial audit unavailable", "tenant_id", record.tenant,
			"country", record.country, "actor_id", record.subject, "route_pattern", r.Pattern,
			"section", section, "reason_code", code, "correlation_id", correlation)
	}
	return correlation
}
