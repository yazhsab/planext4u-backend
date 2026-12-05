package adminops

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/fulfillment"
)

type recordedSettlementAuthority struct {
	auth           fulfillment.PayoutAuthorization
	action, target string
	payload        []byte
	calls          int
	err            error
}

func (s *recordedSettlementAuthority) ApplyPayout(_ context.Context, a fulfillment.PayoutAuthorization, action, target string, raw []byte) error {
	s.auth, s.action, s.target, s.payload = a, action, target, raw
	s.calls++
	return s.err
}

func TestSettlementExecutorRequiresIndependentFreshScopedAuthority(t *testing.T) {
	now := time.Now().UTC()
	principal := adminPrincipal(now, "approving-finance")
	change := Change{ID: "governed-change-001", TenantID: principal.TenantID, Country: principal.Country, RequestedBy: "requesting-finance", Status: StatusPending, Command: Command{Domain: DomainSettlement, Action: ActionSettlementApprove, TargetID: "payout-001", Reason: "Release independently verified earnings", Payload: map[string]any{"payout_id": "payout-001", "expected_revision": 1}}}
	for _, tc := range []struct {
		name  string
		alter func(*Principal, *Change)
	}{
		{"self approval", func(p *Principal, c *Change) { p.SubjectID = c.RequestedBy }},
		{"old MFA", func(p *Principal, _ *Change) { p.AuthenticatedAt = now.Add(-6 * time.Minute) }},
		{"no MFA", func(p *Principal, _ *Change) { p.AuthMethods = nil }},
		{"wrong tenant", func(p *Principal, _ *Change) { p.TenantID = "different-tenant" }},
		{"wrong country", func(p *Principal, _ *Change) { p.Country = "US" }},
		{"no capability", func(p *Principal, _ *Change) { p.Capabilities = map[string]bool{} }},
		{"already executed", func(_ *Principal, c *Change) { c.Status = StatusExecuted }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, c := principal, change
			tc.alter(&p, &c)
			service := &recordedSettlementAuthority{}
			fallback := &recordingExecutor{}
			e, _ := NewSettlementExecutor(service, fallback, func() time.Time { return now })
			if err := e.Execute(p, c); !errors.Is(err, ErrForbidden) || service.calls != 0 || len(fallback.changes) != 0 {
				t.Fatalf("guard err=%v calls=%d fallback=%d", err, service.calls, len(fallback.changes))
			}
		})
	}
	service := &recordedSettlementAuthority{}
	fallback := &recordingExecutor{}
	e, _ := NewSettlementExecutor(service, fallback, func() time.Time { return now })
	for _, action := range []string{ActionSettlementApprove, ActionSettlementRetry, ActionSettlementCancel} {
		c := change
		c.Command.Action = action
		if err := e.Execute(principal, c); err != nil {
			t.Fatal(err)
		}
	}
	var input fulfillment.PayoutRevisionInput
	if err := json.Unmarshal(service.payload, &input); err != nil || input.PayoutID != change.Command.TargetID || input.ExpectedRevision != 1 || service.auth.RequestedBy != change.RequestedBy || service.auth.ApprovedBy != principal.SubjectID || service.auth.ChangeID != change.ID {
		t.Fatalf("lost governed authority %+v %+v %v", service.auth, input, err)
	}
	change.Command.Action = ActionSettlementReconcile
	if err := e.Execute(principal, change); !errors.Is(err, ErrInvalidRequest) || service.calls != 3 {
		t.Fatal("operator payload established reconciliation", err)
	}
	change.Command.Domain = DomainOrder
	if err := e.Execute(Principal{}, change); err != nil || len(fallback.changes) != 1 {
		t.Fatal("unrelated action did not delegate", err)
	}
}

func TestGenericPostgresExecutorCannotEstablishSettlementAuthority(t *testing.T) {
	// Even a misconfigured router with no domain adapter must fail before touching
	// an inspectable generic domain record or recording an execution receipt.
	e := &PostgresDomainExecutor{}
	if err := e.Execute(Principal{}, Change{Command: Command{Domain: DomainSettlement, Action: ActionSettlementReconcile}}); !errors.Is(err, ErrForbidden) {
		t.Fatal(err)
	}
}
