package adminops

import (
	"context"
	"errors"
	"github.com/yazhsab/planext4u-backend/internal/classifiedgeo"
	"testing"
	"time"
)

type recordedClassifiedGeo struct {
	calls int
	auth  classifiedgeo.Authorization
}

func (r *recordedClassifiedGeo) Apply(_ context.Context, a classifiedgeo.Authorization, _ string, _ string, _ []byte) error {
	r.calls++
	r.auth = a
	return nil
}
func TestClassifiedGeoExecutorRequiresIndependentCurrentScopedMFA(t *testing.T) {
	now := time.Now().UTC()
	p := adminPrincipal(now, "approver")
	p.Capabilities[CapabilityCountry] = true
	change := Change{ID: "verified-change-001", TenantID: p.TenantID, Country: p.Country, RequestedBy: "requester", Status: StatusPending, Command: Command{Domain: DomainCountry, Action: classifiedgeo.CreateArea, TargetID: "area-001", Reason: "Verify district registration", Payload: map[string]any{"kind": "DISTRICT"}}}
	for _, alter := range []func(*Principal, *Change){func(p *Principal, c *Change) { p.SubjectID = c.RequestedBy }, func(p *Principal, _ *Change) { p.AuthenticatedAt = now.Add(-6 * time.Minute) }, func(p *Principal, _ *Change) { p.AuthMethods = nil }, func(p *Principal, _ *Change) { p.Country = "NG" }, func(p *Principal, _ *Change) { p.TenantID = "another-tenant" }, func(p *Principal, _ *Change) { p.Capabilities = map[string]bool{} }, func(_ *Principal, c *Change) { c.Status = StatusExecuted }} {
		actor, c := p, change
		alter(&actor, &c)
		authority := &recordedClassifiedGeo{}
		fallback := &recordingExecutor{}
		executor, _ := NewClassifiedGeoExecutor(authority, fallback, func() time.Time { return now })
		if err := executor.Execute(actor, c); !errors.Is(err, ErrForbidden) || authority.calls != 0 || len(fallback.changes) != 0 {
			t.Fatal(err, authority.calls, len(fallback.changes))
		}
	}
	authority := &recordedClassifiedGeo{}
	fallback := &recordingExecutor{}
	executor, _ := NewClassifiedGeoExecutor(authority, fallback, func() time.Time { return now })
	for _, action := range []string{classifiedgeo.CreateArea, classifiedgeo.UpdateArea, classifiedgeo.AssignDistrict} {
		c := change
		c.Command.Action = action
		if err := executor.Execute(p, c); err != nil {
			t.Fatal(err)
		}
	}
	if authority.calls != 3 || authority.auth.RequestedBy != change.RequestedBy || authority.auth.ApprovedBy != p.SubjectID || authority.auth.ChangeID != change.ID {
		t.Fatal(authority)
	}
	change.Command.Action = "UPDATE_GEOGRAPHY"
	if err := executor.Execute(p, change); err != nil || len(fallback.changes) != 1 {
		t.Fatal("unrelated organization action was not delegated", err)
	}
}
