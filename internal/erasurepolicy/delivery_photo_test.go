package erasurepolicy

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestUnusedDeliveryPhotoProposalRequiresExactIndiaCohort(t *testing.T) {
	const tenant = "11111111-1111-4111-8111-111111111111"
	const rider = "22222222-2222-4222-8222-222222222222"
	scope := Scope{TenantID: tenant, IssuingCountry: "IN"}
	base := map[string]any{
		"jurisdiction": "IN", "expected_revision": 2, "expected_asset_revision": 3,
		"evidence_id":   "33333333-3333-4333-8333-333333333333",
		"task_id":       "44444444-4444-4444-8444-444444444444",
		"order_id":      "55555555-5555-4555-8555-555555555555",
		"customer_id":   "66666666-6666-4666-8666-666666666666",
		"used_photo_id": "77777777-7777-4777-8777-777777777777",
		"asset_id":      "88888888-8888-4888-8888-888888888888",
	}
	raw, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := parseOperation(scope, ReserveUnusedDeliveryPhoto, rider, raw)
	if err != nil || parsed.DeliveryPhoto == nil || parsed.DeliveryPhoto.AssetID != base["asset_id"] ||
		parsed.ReleaseEvidenceID != base["evidence_id"] || *parsed.ExpectedRevision != 2 ||
		!IsExecutionAction(ReserveUnusedDeliveryPhoto) || !IsAction(ReserveUnusedDeliveryPhoto) {
		t.Fatalf("exact proposal rejected or lost owner identifiers: %+v %v", parsed, err)
	}
	for _, field := range []string{"evidence_id", "task_id", "order_id", "customer_id", "used_photo_id", "asset_id"} {
		for _, value := range []any{nil, "", "00000000-0000-0000-0000-000000000000", "urn:uuid:" + base[field].(string)} {
			proposal := make(map[string]any, len(base))
			for key, original := range base {
				proposal[key] = original
			}
			proposal[field] = value
			raw, _ := json.Marshal(proposal)
			if _, err := parseOperation(scope, ReserveUnusedDeliveryPhoto, rider, raw); !errors.Is(err, ErrInvalid) {
				t.Errorf("invalid %s admitted: %v (%v)", field, value, err)
			}
		}
	}
	for _, change := range []map[string]any{
		{"jurisdiction": "NG"}, {"jurisdiction": "GLOBAL"},
		{"expected_revision": 0}, {"expected_revision": 1 << 53}, {"expected_revision": 1.5},
		{"expected_asset_revision": 4}, {"expected_asset_revision": nil},
		{"asset_id": base["used_photo_id"]}, {"namespace_id": tenant},
	} {
		proposal := make(map[string]any, len(base))
		for key, original := range base {
			proposal[key] = original
		}
		for key, value := range change {
			proposal[key] = value
		}
		raw, _ := json.Marshal(proposal)
		if _, err := parseOperation(scope, ReserveUnusedDeliveryPhoto, rider, raw); !errors.Is(err, ErrInvalid) {
			t.Errorf("altered cohort admitted: %v (%v)", change, err)
		}
	}
	for _, country := range []string{"NG", "US", ""} {
		if _, err := parseOperation(Scope{TenantID: tenant, IssuingCountry: country}, ReserveUnusedDeliveryPhoto, rider, raw); !errors.Is(err, ErrInvalid) {
			t.Errorf("foreign launch scope admitted: %q (%v)", country, err)
		}
	}
}
