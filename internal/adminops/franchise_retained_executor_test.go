package adminops

import (
	"errors"
	"testing"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/franchise"
)

func TestRetainedCostExecutorRequiresCurrentFinancialPolicyBeforeAuthority(t *testing.T) {
	now := time.Now().UTC()
	fallback, _ := NewMemoryDomainExecutor(func() time.Time { return now })
	// The nil source is intentional: every denied command must stop before any
	// source I/O even when old session-era capabilities look permissive.
	e := &FranchiseExecutor{fallback: fallback, clock: func() time.Time { return now }}
	for _, action := range []string{franchise.ApproveRetainedCosts, franchise.RevokeRetainedCosts} {
		p := Principal{TenantID: "tenant", Country: "IN", SubjectID: "reviewer", AuthenticatedAt: now, AuthMethods: []string{"mfa"}, Capabilities: map[string]bool{CapabilityFranchise: true}}
		c := Change{ID: "retained-change-001", TenantID: p.TenantID, Country: p.Country, RequestedBy: "requester", Status: StatusPending, Command: Command{Domain: DomainFranchise, Action: action, TargetID: "source", Reason: "Independently verified retained cost evidence", Payload: map[string]any{}}}
		if err := e.Execute(p, c); !errors.Is(err, ErrForbidden) {
			t.Fatal("legacy capability executed new financial authority", action, err)
		}
		p.PolicyEvaluated = true
		p.PolicyPermissions = map[string]bool{"PARTNER_HUB:PUBLISH": true, "PARTNER_HUB:DELETE": true}
		if err := e.Execute(p, c); !errors.Is(err, ErrForbidden) {
			t.Fatal("wrong live section executed financial authority", action, err)
		}
	}
}
