package adreconciliation

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func validFeeTaxRequest() FeeTaxRequest {
	return FeeTaxRequest{ChangeID: "change-" + strings.Repeat("a", 64), OriginalChangeID: "change-" + strings.Repeat("b", 64),
		TenantID: "11111111-1111-4111-8111-111111111111", CountryCode: "IN", Provider: "ADMOB", PublisherID: "publisher-a", SettlementAccountID: "account-a",
		StatementReference: "statement-a", ConfirmationReference: "confirmation-a", RequestedBy: "22222222-2222-4222-8222-222222222222", ApprovedBy: "33333333-3333-4333-8333-333333333333", Reason: "Review evidenced fee and tax treatment"}
}

func TestFeeTaxCommandAuthorityIdentity(t *testing.T) {
	r := validFeeTaxRequest()
	if !r.valid() {
		t.Fatal("valid reference-only request rejected")
	}
	fingerprint := feeTaxFingerprint(r)
	for _, tc := range []struct {
		name string
		edit func(*FeeTaxRequest)
	}{
		{"command", func(r *FeeTaxRequest) { r.ChangeID = "change-" + strings.Repeat("c", 64) }},
		{"original", func(r *FeeTaxRequest) { r.OriginalChangeID = "change-" + strings.Repeat("c", 64) }},
		{"tenant", func(r *FeeTaxRequest) { r.TenantID = "44444444-4444-4444-8444-444444444444" }},
		{"country", func(r *FeeTaxRequest) { r.CountryCode = "NG" }},
		{"provider", func(r *FeeTaxRequest) { r.Provider = "OTHER" }},
		{"publisher", func(r *FeeTaxRequest) { r.PublisherID = "publisher-b" }},
		{"account", func(r *FeeTaxRequest) { r.SettlementAccountID = "account-b" }},
		{"statement", func(r *FeeTaxRequest) { r.StatementReference = "statement-b" }},
		{"confirmation", func(r *FeeTaxRequest) { r.ConfirmationReference = "confirmation-b" }},
		{"revision", func(r *FeeTaxRequest) { r.ExpectedRevision = 1 }},
		{"requester", func(r *FeeTaxRequest) { r.RequestedBy = "44444444-4444-4444-8444-444444444444" }},
		{"approver", func(r *FeeTaxRequest) { r.ApprovedBy = "44444444-4444-4444-8444-444444444444" }},
		{"reason", func(r *FeeTaxRequest) { r.Reason += " changed" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := r
			tc.edit(&changed)
			if feeTaxFingerprint(changed) == fingerprint {
				t.Fatal("changed financial authority reused command identity")
			}
		})
	}
	old := ApplyRequest{ChangeID: r.ChangeID, TenantID: r.TenantID, CountryCode: r.CountryCode, Provider: r.Provider, PublisherID: r.PublisherID, SettlementAccountID: r.SettlementAccountID, RequestedBy: r.RequestedBy, ApprovedBy: r.ApprovedBy, Reason: r.Reason, RemittanceReference: r.StatementReference, BankMovementReference: r.ConfirmationReference}
	if requestFingerprint(old) == fingerprint || splitCreditAdjustmentFingerprint(ApplyAdjustmentRequest{ApplyRequest: old, OriginalChangeID: r.OriginalChangeID}) == fingerprint {
		t.Fatal("fee approval reused a cash effect namespace")
	}
}

func TestFeeTaxRequestRejectsInvalidScopeAndRevision(t *testing.T) {
	for _, edit := range []func(*FeeTaxRequest){
		func(r *FeeTaxRequest) { r.CountryCode = "NG" }, func(r *FeeTaxRequest) { r.CountryCode = "in" }, func(r *FeeTaxRequest) { r.OriginalChangeID = r.ChangeID },
		func(r *FeeTaxRequest) { r.ChangeID = "ordinary-reference" }, func(r *FeeTaxRequest) { r.OriginalChangeID = "ordinary-reference" },
		func(r *FeeTaxRequest) { r.ExpectedRevision = -1 }, func(r *FeeTaxRequest) { r.ExpectedRevision = 10000 }, func(r *FeeTaxRequest) { r.ExpectedRevision = 1 << 62 },
		func(r *FeeTaxRequest) { r.ApprovedBy = r.RequestedBy }, func(r *FeeTaxRequest) { r.ApprovedBy = "00000000-0000-0000-0000-000000000000" },
		func(r *FeeTaxRequest) { r.TenantID = "00000000-0000-0000-0000-000000000000" }, func(r *FeeTaxRequest) { r.RequestedBy = "not-an-identity" },
		func(r *FeeTaxRequest) { r.StatementReference = "https://source.test/document" }, func(r *FeeTaxRequest) { r.ConfirmationReference = "" },
		func(r *FeeTaxRequest) { r.Reason = "short" }, func(r *FeeTaxRequest) { r.Reason = " leading review reason" }, func(r *FeeTaxRequest) { r.Reason = "review\x00reason" },
	} {
		r := validFeeTaxRequest()
		edit(&r)
		if r.valid() {
			t.Fatal("invalid fee approval accepted", r)
		}
	}
	r := validFeeTaxRequest()
	r.ExpectedRevision = 9999
	if !r.valid() {
		t.Fatal("last bounded revision rejected")
	}
}

func TestFeeTaxCannotRunWithoutCurrentOwnerAndApproval(t *testing.T) {
	var s *Service
	r := validFeeTaxRequest()
	if s.SupportsFeeTax() {
		t.Fatal("missing service supports source I/O")
	}
	if _, err := s.ApplyFeeTax(context.Background(), r, nil, nil); !errors.Is(err, ErrForbidden) {
		t.Fatal(err)
	}
	if err := s.ReadyFeeTax(context.Background()); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
}
