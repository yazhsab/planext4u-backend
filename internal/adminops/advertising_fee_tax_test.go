package adminops

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestFeeTaxCommandOnlyAcceptsReferencesAndReviewedRevision(t *testing.T) {
	c := Command{Domain: DomainPolicy, Action: ActionReconcileAdFeeTax, TargetID: "change-" + strings.Repeat("a", 64), Payload: map[string]any{"statement_reference": "statement-1", "account_confirmation_reference": "confirmation-1", "expected_revision": json.Number("0")}}
	if p, a, rev, ok := adFeeTaxTerms(c, false); !ok || p != "statement-1" || a != "confirmation-1" || rev != 0 || !IsAdCashReconciliation(c) {
		t.Fatal("valid reference-only command rejected")
	}
	for _, value := range []any{nil, "0", true, -1, 1.5, 10000, 1 << 60, json.Number("1e1")} {
		bad := c
		bad.Payload = map[string]any{"statement_reference": "statement-1", "account_confirmation_reference": "confirmation-1", "expected_revision": value}
		if _, _, _, ok := adFeeTaxTerms(bad, false); ok {
			t.Fatal("invalid reviewed revision accepted", value)
		}
	}
	for _, key := range []string{"amount_minor", "gross_amount_minor", "charges", "tax_jurisdiction", "recognition_basis", "accounting_policy_reference", "original_change_id", "provider", "tenant_id", "binding_sha256"} {
		bad := c
		bad.Payload = map[string]any{"statement_reference": "statement-1", "account_confirmation_reference": "confirmation-1", "expected_revision": 0, key: "caller-value"}
		if _, _, ok := adCashReferences(bad, false); ok {
			t.Fatal("caller supplied protected financial authority", key)
		}
	}
	for _, target := range []string{AdCashTarget, AdZeroCashTarget, AdSplitCreditTarget, "change-a"} {
		bad := c
		bad.TargetID = target
		if _, _, _, ok := adFeeTaxTerms(bad, false); ok {
			t.Fatal("unscoped original accepted", target)
		}
	}
	c.Payload["binding_sha256"] = "synthetic-binding"
	if _, _, _, ok := adFeeTaxTerms(c, true); !ok {
		t.Fatal("server-bound fee proposal rejected")
	}
}

func TestFeeTaxBindingKeepsLegacyFingerprintsAndIndependentActivation(t *testing.T) {
	b := AdvertisingCashBinding{}
	old := map[string]string{}
	for _, action := range []string{ActionReconcileAdCash, ActionReconcileAdCashAdjustment, ActionReconcileAdCashNetting, ActionReconcileAdZeroCash, ActionReconcileAdSplitCredits, ActionReconcileAdSplitDebit, ActionAttributeAdGeography} {
		old[action] = b.commandFingerprint(Command{Action: action})
	}
	fee := Command{Domain: DomainPolicy, Action: ActionReconcileAdFeeTax}
	before := b.commandFingerprint(fee)
	b.FeeTaxEnabled = true
	for action, digest := range old {
		if b.commandFingerprint(Command{Action: action}) != digest || digest == before {
			t.Fatal("fee activation changed or reused legacy binding", action)
		}
	}
	if b.commandFingerprint(fee) != before {
		t.Fatal("execution switch changed immutable binding")
	}
	b.BankAuthorityID = "different-bank"
	if b.commandFingerprint(fee) == before {
		t.Fatal("fee statement lost bank authority binding")
	}
}
