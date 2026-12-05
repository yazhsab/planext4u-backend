package adminops

import "testing"

func TestSplitCreditProposalCannotSupplyMoneyOrChangeLegacyBindings(t *testing.T) {
	c := Command{Domain: DomainPolicy, Action: ActionReconcileAdSplitCredits, TargetID: AdSplitCreditTarget, Payload: map[string]any{"publisher_remittance_reference": "split-publisher-reference", "account_confirmation_reference": "complete-account-confirmation"}}
	if p, a, ok := adCashReferences(c, false); !ok || p != "split-publisher-reference" || a != "complete-account-confirmation" {
		t.Fatal("valid split references rejected")
	}
	for _, key := range []string{"amount_minor", "gross_amount_minor", "credits", "transfers", "tenant_id", "binding_sha256"} {
		bad := c
		bad.Payload = map[string]any{"publisher_remittance_reference": "split-publisher-reference", "account_confirmation_reference": "complete-account-confirmation", key: "caller-value"}
		if _, _, ok := adCashReferences(bad, false); ok {
			t.Fatal("proposal supplied protected accounting authority", key)
		}
	}
	for _, target := range []string{AdCashTarget, AdZeroCashTarget, "change-a"} {
		bad := c
		bad.TargetID = target
		if _, _, ok := adCashReferences(bad, false); ok {
			t.Fatal("split proposal used another accounting target")
		}
	}
	b := AdvertisingCashBinding{}
	legacy := map[string]string{}
	for _, action := range []string{ActionReconcileAdCash, ActionReconcileAdCashAdjustment, ActionReconcileAdCashNetting, ActionReconcileAdZeroCash, ActionAttributeAdGeography} {
		legacy[action] = b.commandFingerprint(Command{Action: action})
	}
	b.SplitCreditsEnabled = true
	for action, digest := range legacy {
		if b.commandFingerprint(Command{Action: action}) != digest {
			t.Fatal("split activation changed a previous proposal binding", action)
		}
		if b.commandFingerprint(c) == digest {
			t.Fatal("split binding reused another accounting namespace", action)
		}
	}
	before := b.commandFingerprint(c)
	b.BankAuthorityID = "different-bank-authority"
	if b.commandFingerprint(c) == before {
		t.Fatal("split proposal lost its independent account binding")
	}
}
