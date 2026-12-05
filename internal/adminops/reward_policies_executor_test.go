package adminops

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/onboardingreward"
	"github.com/yazhsab/planext4u-backend/internal/social"
)

type recordedRewardPolicies struct {
	registration []onboardingreward.Authorization
	creator      []social.RewardAuthorization
}

func (r *recordedRewardPolicies) Apply(_ context.Context, a onboardingreward.Authorization, _, _ string, _ []byte) error {
	r.registration = append(r.registration, a)
	return nil
}
func (r *recordedRewardPolicies) ApplyRewardPolicy(_ context.Context, a social.RewardAuthorization, _, _ string, _ []byte) error {
	r.creator = append(r.creator, a)
	return nil
}

func TestRewardPoliciesRequireIndependentCurrentScopedMFA(t *testing.T) {
	now := time.Now().UTC()
	p := adminPrincipal(now, "approver")
	p.Capabilities[CapabilityPolicy] = true
	base := Change{ID: "reward-policy-change-0001", TenantID: p.TenantID, Country: p.Country, RequestedBy: "requester", Status: StatusPending, Command: Command{Domain: DomainPolicy, TargetID: "policy-0001", Reason: "Publish reviewed reward policy", Payload: map[string]any{"expected_revision": 0}}}
	for _, action := range []string{onboardingreward.PublishPolicy, social.SetRewardPolicy} {
		base.Command.Action = action
		for _, test := range []struct {
			name  string
			alter func(*Principal, *Change)
		}{
			{"self approval", func(p *Principal, c *Change) { p.SubjectID = c.RequestedBy }},
			{"stale MFA", func(p *Principal, _ *Change) { p.AuthenticatedAt = now.Add(-6 * time.Minute) }},
			{"missing MFA", func(p *Principal, _ *Change) { p.AuthMethods = nil }},
			{"country change", func(p *Principal, _ *Change) { p.Country = "NG" }},
			{"tenant change", func(p *Principal, _ *Change) { p.TenantID = "another-tenant" }},
			{"revoked capability", func(p *Principal, _ *Change) { p.Capabilities = map[string]bool{} }},
			{"already applied", func(_ *Principal, c *Change) { c.Status = StatusExecuted }},
			{"rejected", func(_ *Principal, c *Change) { c.Status = StatusRejected }},
		} {
			t.Run(action+"/"+test.name, func(t *testing.T) {
				actor, change := p, base
				test.alter(&actor, &change)
				authority := &recordedRewardPolicies{}
				fallback := &recordingExecutor{}
				executor, _ := NewRewardPoliciesExecutor(authority, authority, fallback, func() time.Time { return now })
				if e := executor.Execute(actor, change); !errors.Is(e, ErrForbidden) || len(authority.registration)+len(authority.creator)+len(fallback.changes) != 0 {
					t.Fatal("unauthorized policy reached owner", e, authority, fallback)
				}
			})
		}
	}
	authority := &recordedRewardPolicies{}
	fallback := &recordingExecutor{}
	executor, _ := NewRewardPoliciesExecutor(authority, authority, fallback, func() time.Time { return now })
	for _, action := range []string{onboardingreward.PublishPolicy, social.SetRewardPolicy} {
		base.Command.Action = action
		if e := executor.Execute(p, base); e != nil {
			t.Fatal(e)
		}
	}
	if len(authority.registration) != 1 || len(authority.creator) != 1 || authority.registration[0].ApprovedBy != p.SubjectID || authority.creator[0].RequestedBy != base.RequestedBy || authority.creator[0].ChangeID != base.ID {
		t.Fatal("independent authority not preserved", authority)
	}
	base.Command.Action = "UPDATE_AUDIENCE"
	if e := executor.Execute(p, base); e != nil || len(fallback.changes) != 1 {
		t.Fatal("unrelated policy was not delegated", e)
	}
}
