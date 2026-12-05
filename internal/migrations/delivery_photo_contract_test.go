package migrations

import (
	"os"
	"strings"
	"testing"
)

func TestDeliveryPhotoTombstoneContractsCannotWidenOwnerAuthority(t *testing.T) {
	for _, spec := range []struct {
		service, file, name string
		version             int64
	}{
		{"media", "000021_unused_delivery_photo_tombstones", "unused_delivery_photo_tombstones", 21},
		{"commerce", "000031_unused_delivery_photo_tombstone_reference", "unused_delivery_photo_tombstone_reference", 31},
		{"ordering", "000033_unused_delivery_photo_tombstone_reference", "unused_delivery_photo_tombstone_reference", 33},
	} {
		t.Run(spec.service, func(t *testing.T) {
			raw, err := os.ReadFile("../../migrations/" + spec.service + "/" + spec.file + ".up.sql")
			if err != nil {
				t.Fatal(err)
			}
			base := Migration{Service: spec.service, Version: spec.version, Name: spec.name, Up: string(raw)}
			if err := validateOwnership(base); err != nil {
				t.Fatal("narrow source-owner contract rejected", err)
			}
			for _, extra := range []string{
				`SELECT * FROM identity.identities;`,
				`SELECT * FROM admin.changes;`,
				`UPDATE fulfillment.delivery_tasks SET status='DELIVERED';`,
				`DELETE FROM identity.identities;`,
				`GRANT EXECUTE ON FUNCTION configuration.scoped_account_erasure_retention_days(uuid,text,text,bigint,uuid,text,text) TO PUBLIC;`,
				`SET ROLE planext4u_identity_owner;`,
			} {
				candidate := base
				candidate.Up += "\n" + extra
				if err := validateOwnership(candidate); err == nil {
					t.Fatalf("foreign authority widened: %s", extra)
				}
			}
			base.Version++
			if err := validateOwnership(base); err == nil {
				t.Fatal("source-owner exception escaped its exact migration")
			}
		})
	}
	// Launch scope is deliberately narrower than the legacy retention registry.
	for _, file := range []string{
		"fulfillment/000043_unused_delivery_photo_proof",
		"ordering/000032_unused_delivery_photo_reference",
		"commerce/000030_unused_delivery_photo_replay",
		"admin/000012_unused_delivery_photo_tombstone_approval",
		"media/000021_unused_delivery_photo_tombstones",
	} {
		raw, err := os.ReadFile("../../migrations/" + file + ".up.sql")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), "country='IN'") || strings.Contains(string(raw), "'NG'") {
			t.Fatalf("new delivery-photo admission is not India-only: %s", file)
		}
	}
}
