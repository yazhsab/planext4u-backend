package adminops

import (
	"strings"
	"testing"
)

func TestSplitDebitProposalIsDistinctBoundAndCannotSupplyMoney(t *testing.T) {
	c := Command{Domain: DomainPolicy, Action: ActionReconcileAdSplitDebit, TargetID: "change-" + strings.Repeat("a", 64), Payload: map[string]any{"publisher_adjustment_reference": "publisher-debit", "bank_debit_reference": "bank-debit"}}
	if p, a, ok := adCashReferences(c, false); !ok || p != "publisher-debit" || a != "bank-debit" {
		t.Fatal("valid split debit references refused")
	}
	for _, key := range []string{"amount_minor", "original_credit_id", "original_transfer_reference", "original_bank_movement_reference", "currency", "tenant_id", "binding_sha256"} {
		bad := c
		bad.Payload = map[string]any{"publisher_adjustment_reference": "publisher-debit", "bank_debit_reference": "bank-debit", key: "caller-value"}
		if _, _, ok := adCashReferences(bad, false); ok {
			t.Fatal("caller supplied protected split debit authority", key)
		}
	}
	for _, target := range []string{AdCashTarget, AdSplitCreditTarget, AdZeroCashTarget, "change-a"} {
		bad := c
		bad.TargetID = target
		if _, _, ok := adCashReferences(bad, false); ok {
			t.Fatal("physical debit accepted an invalid original identity", target)
		}
	}
	b := AdvertisingCashBinding{}
	legacy := map[string]string{}
	for _, action := range []string{ActionReconcileAdCash, ActionReconcileAdCashAdjustment, ActionReconcileAdCashNetting, ActionReconcileAdZeroCash, ActionReconcileAdSplitCredits, ActionAttributeAdGeography} {
		legacy[action] = b.commandFingerprint(Command{Action: action})
	}
	b.SplitDebitsEnabled = true
	for action, digest := range legacy {
		if b.commandFingerprint(Command{Action: action}) != digest || b.commandFingerprint(c) == digest {
			t.Fatal("new debit activation changed or reused a previous namespace", action)
		}
	}
	before := b.commandFingerprint(c)
	b.BankAuthorityID = "different-authority"
	if b.commandFingerprint(c) == before {
		t.Fatal("physical debit lost independent bank binding")
	}
}
