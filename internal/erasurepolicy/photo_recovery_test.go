package erasurepolicy

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestPhotoRestoreRecoveryRequiresIndiaAndExactIncident(t *testing.T) {
	const tenant = "11111111-1111-4111-8111-111111111111"
	const rider = "22222222-2222-4222-8222-222222222222"
	scope := Scope{TenantID: tenant, IssuingCountry: "IN"}
	base := map[string]any{
		"jurisdiction": "IN", "expected_revision": int64(2),
		"evidence_id":       "33333333-3333-4333-8333-333333333333",
		"namespace_id":      "44444444-4444-4444-8444-444444444444",
		"descriptor_sha256": strings.Repeat("a", 64),
		"restore_id":        "55555555-5555-4555-8555-555555555555",
		"source_generation": int64(1), "source_checkpoint_sha256": strings.Repeat("b", 64),
		"source_inventory_sha256": strings.Repeat("c", 64),
		"asset_id":                "66666666-6666-4666-8666-666666666666",
		"anchor_sha256":           strings.Repeat("d", 64), "prior_pending_sha256": strings.Repeat("e", 64),
	}
	raw, _ := json.Marshal(base)
	op, err := parseOperation(scope, RecoverBoundDeliveryPhotos, rider, raw)
	if err != nil || op.RestoreRecovery == nil || op.RestoreRecovery.AssetID != base["asset_id"] ||
		op.NamespaceID != base["namespace_id"] || !IsExecutionAction(RecoverBoundDeliveryPhotos) {
		t.Fatalf("exact India recovery rejected: %+v %v", op, err)
	}
	for _, field := range []string{"evidence_id", "namespace_id", "restore_id", "asset_id"} {
		for _, value := range []any{nil, "", "00000000-0000-0000-0000-000000000000", "urn:uuid:" + base[field].(string)} {
			t.Run(field+"/"+stringValue(value), func(t *testing.T) {
				proposal := clonePhotoRecoveryProposal(base)
				proposal[field] = value
				assertInvalidPhotoRecovery(t, scope, rider, proposal)
			})
		}
	}
	for _, field := range []string{"descriptor_sha256", "source_checkpoint_sha256", "source_inventory_sha256", "anchor_sha256", "prior_pending_sha256"} {
		for _, value := range []any{nil, "", strings.Repeat("0", 64), strings.Repeat("A", 64), strings.Repeat("f", 63)} {
			t.Run(field+"/"+stringValue(value), func(t *testing.T) {
				proposal := clonePhotoRecoveryProposal(base)
				proposal[field] = value
				assertInvalidPhotoRecovery(t, scope, rider, proposal)
			})
		}
	}
	for _, field := range []string{"expected_revision", "source_generation"} {
		for _, value := range []any{nil, int64(0), int64(-1), 1.5, int64(1 << 53), "2"} {
			t.Run(field+"/"+stringValue(value), func(t *testing.T) {
				proposal := clonePhotoRecoveryProposal(base)
				proposal[field] = value
				assertInvalidPhotoRecovery(t, scope, rider, proposal)
			})
		}
		proposal := clonePhotoRecoveryProposal(base)
		proposal[field] = maxExactRecoveryInteger
		raw, _ := json.Marshal(proposal)
		if _, err := parseOperation(scope, RecoverBoundDeliveryPhotos, rider, raw); err != nil {
			t.Fatalf("exact maximum %s rejected: %v", field, err)
		}
	}
	for _, country := range []string{"NG", "US", "GLOBAL", ""} {
		proposal := clonePhotoRecoveryProposal(base)
		proposal["jurisdiction"] = country
		assertInvalidPhotoRecovery(t, scope, rider, proposal)
		proposal["jurisdiction"] = "IN"
		assertInvalidPhotoRecovery(t, Scope{TenantID: tenant, IssuingCountry: country}, rider, proposal)
		proposal["jurisdiction"] = country
		assertInvalidPhotoRecovery(t, Scope{TenantID: tenant, IssuingCountry: country}, rider, proposal)
	}
	proposal := clonePhotoRecoveryProposal(base)
	proposal["unexpected"] = true
	assertInvalidPhotoRecovery(t, scope, rider, proposal)
	for _, target := range []string{"", "not-an-account", "urn:uuid:" + rider} {
		assertInvalidPhotoRecovery(t, scope, target, base)
	}
}

func clonePhotoRecoveryProposal(base map[string]any) map[string]any {
	copy := make(map[string]any, len(base))
	for key, value := range base {
		copy[key] = value
	}
	return copy
}

func stringValue(value any) string {
	raw, _ := json.Marshal(value)
	return string(raw)
}

func assertInvalidPhotoRecovery(t *testing.T, scope Scope, rider string, proposal map[string]any) {
	t.Helper()
	raw, err := json.Marshal(proposal)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseOperation(scope, RecoverBoundDeliveryPhotos, rider, raw); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unsafe recovery accepted: %s (%v)", raw, err)
	}
}
