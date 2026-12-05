package adminops

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestGeographicApprovalReferencesCannotSupplyRevenueOrLoseRevision(t *testing.T) {
	c := Command{Domain: DomainPolicy, Action: ActionAttributeAdGeography, TargetID: "change-" + strings.Repeat("a", 64), Payload: map[string]any{"allocation_reference": "allocation-reference", "expected_revision": json.Number("2")}}
	if ref, revision, ok := adGeographyTerms(c, false); !ok || ref != "allocation-reference" || revision != 2 {
		t.Fatal("valid reference rejected", ref, revision, ok)
	}
	for _, revision := range []any{nil, -1, 1.5, "1", json.Number("9007199254740991")} {
		bad := c
		bad.Payload = map[string]any{"allocation_reference": "allocation-reference", "expected_revision": revision}
		if _, _, ok := adGeographyTerms(bad, false); ok {
			t.Fatal("invalid revision accepted", revision)
		}
	}
	for _, key := range []string{"amount_minor", "lines", "binding_sha256", "tenant_id"} {
		bad := c
		bad.Payload = map[string]any{"allocation_reference": "allocation-reference", "expected_revision": 0, key: "caller-input"}
		if _, _, ok := adGeographyTerms(bad, false); ok {
			t.Fatal("caller supplied accounting authority", key)
		}
	}
	legacy := AdvertisingCashBinding{}
	before := legacy.commandFingerprint(Command{Action: ActionReconcileAdCash})
	legacy.GeographicAuthorityID = "new-independent-authority"
	if before != legacy.commandFingerprint(Command{Action: ActionReconcileAdCash}) {
		t.Fatal("geography activation changed an existing cash proposal binding")
	}
	if legacy.commandFingerprint(c) == before {
		t.Fatal("geographic authority missing from new approval binding")
	}
}
