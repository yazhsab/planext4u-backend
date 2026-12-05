package erasurepolicy

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestBoundDeliveryPhotoPhysicalProposalRequiresLogicalReservationAndExactStorage(t *testing.T) {
	const tenant = "11111111-1111-4111-8111-111111111111"
	const rider = "22222222-2222-4222-8222-222222222222"
	scope := Scope{TenantID: tenant, IssuingCountry: "IN"}
	base := map[string]any{"jurisdiction": "IN", "expected_revision": 2, "expected_asset_revision": 4, "evidence_id": "33333333-3333-4333-8333-333333333333", "task_id": "44444444-4444-4444-8444-444444444444", "order_id": "55555555-5555-4555-8555-555555555555", "customer_id": "66666666-6666-4666-8666-666666666666", "used_photo_id": "77777777-7777-4777-8777-777777777777", "asset_id": "88888888-8888-4888-8888-888888888888", "namespace_id": "99999999-9999-4999-8999-999999999999", "descriptor_sha256": strings.Repeat("a", 64), "reservation_change_id": "change-" + strings.Repeat("b", 64)}
	raw, _ := json.Marshal(base)
	parsed, err := parseOperation(scope, EraseBoundDeliveryPhotos, rider, raw)
	if err != nil || parsed.DeliveryPhoto == nil || parsed.DeliveryPhoto.ExpectedAssetRevision != 4 || parsed.NamespaceID != base["namespace_id"] || parsed.ReservationChangeID != base["reservation_change_id"] || !IsAction(EraseBoundDeliveryPhotos) {
		t.Fatalf("physical proposal lost binding: %+v %v", parsed, err)
	}
	for _, field := range []string{"evidence_id", "task_id", "order_id", "customer_id", "used_photo_id", "asset_id", "namespace_id"} {
		for _, value := range []any{nil, "", "00000000-0000-0000-0000-000000000000", "urn:uuid:" + base[field].(string)} {
			proposal := map[string]any{}
			for k, v := range base {
				proposal[k] = v
			}
			proposal[field] = value
			raw, _ := json.Marshal(proposal)
			if _, err := parseOperation(scope, EraseBoundDeliveryPhotos, rider, raw); !errors.Is(err, ErrInvalid) {
				t.Errorf("invalid %s accepted: %v", field, value)
			}
		}
	}
	for _, change := range []map[string]any{{"jurisdiction": "NG"}, {"jurisdiction": "GLOBAL"}, {"expected_revision": 1 << 53}, {"expected_revision": 1.5}, {"expected_revision": 0}, {"expected_asset_revision": 3}, {"asset_id": base["used_photo_id"]}, {"descriptor_sha256": strings.Repeat("0", 64)}, {"descriptor_sha256": strings.Repeat("A", 64)}, {"reservation_change_id": "not-a-reservation"}, {"reservation_change_id": nil}, {"unexpected": true}} {
		proposal := map[string]any{}
		for k, v := range base {
			proposal[k] = v
		}
		for k, v := range change {
			proposal[k] = v
		}
		raw, _ := json.Marshal(proposal)
		if _, err := parseOperation(scope, EraseBoundDeliveryPhotos, rider, raw); !errors.Is(err, ErrInvalid) {
			t.Errorf("altered physical scope accepted: %v", change)
		}
	}
	raw, _ = json.Marshal(base)
	for _, country := range []string{"NG", "US", ""} {
		if _, err := parseOperation(Scope{TenantID: tenant, IssuingCountry: country}, EraseBoundDeliveryPhotos, rider, raw); !errors.Is(err, ErrInvalid) {
			t.Fatal("foreign launch scope accepted")
		}
	}
	if _, err := parseOperation(scope, ReserveUnusedDeliveryPhoto, rider, raw); !errors.Is(err, ErrInvalid) {
		t.Fatal("physical request accepted as logical reservation")
	}
}
