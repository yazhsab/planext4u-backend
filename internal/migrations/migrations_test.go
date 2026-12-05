package migrations

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

func TestCreatorReadContractCannotGrantForeignWritesOrPrivateReads(t *testing.T) {
	raw, err := os.ReadFile("../../migrations/social/000011_verified_telemetry_creator_rewards.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	base := Migration{Service: "social", Version: 11, Name: "verified_telemetry_creator_rewards", Up: string(raw)}
	if err := validateOwnership(base); err != nil {
		t.Fatal("approved narrow read contract rejected", err)
	}
	for _, extra := range []string{
		`UPDATE identity.telemetry_subject_authority SET active=true;`,
		`UPDATE "identity"."telemetry_subject_authority" SET active=true;`,
		`DELETE FROM wallet.social_creator_credit_receipts;`,
		`CREATE VIEW identity.foreign_view AS SELECT 1;`,
		`DROP SCHEMA identity;`,
		`SELECT * FROM identity.sessions;`,
		`GRANT SELECT ON identity.telemetry_subject_authority TO PUBLIC;`,
		`SET ROLE planext4u_identity_owner;`,
		`SET SESSION AUTHORIZATION planext4u_identity_owner;`,
	} {
		candidate := base
		candidate.Up += "\n" + extra
		if err := validateOwnership(candidate); err == nil {
			t.Fatalf("read contract widened authority: %s", extra)
		}
	}
	base.Service, base.Version = "catalog", 2
	if err := validateOwnership(base); err == nil {
		t.Fatal("read exception escaped its owning migration")
	}
}

func TestCarrierFundingMigrationsCannotWidenSourceOwnerAuthority(t *testing.T) {
	for _, spec := range []struct {
		owner, name, file string
		version           int64
	}{
		{"commerce", "carrier_checkout_funding", "000027_carrier_checkout_funding", 27},
		{"ordering", "carrier_checkout_funding", "000029_carrier_checkout_funding", 29},
		{"fulfillment", "carrier_checkout_funding", "000040_carrier_checkout_funding", 40},
		{"wallet", "carrier_catalog_cash_debit", "000016_carrier_catalog_cash_debit", 16},
		{"commerce", "carrier_retained_funding", "000028_carrier_retained_funding", 28},
		{"ordering", "carrier_retained_funding", "000030_carrier_retained_funding", 30},
		{"fulfillment", "carrier_retained_funding", "000041_carrier_retained_funding", 41},
		{"wallet", "carrier_retained_funding", "000017_carrier_retained_funding", 17},
		{"commerce", "saved_address_carrier_restore", "000029_saved_address_carrier_restore", 29},
		{"ordering", "saved_address_carrier_delivery", "000031_saved_address_carrier_delivery", 31},
		{"fulfillment", "saved_address_carrier_delivery", "000042_saved_address_carrier_delivery", 42},
	} {
		raw, err := os.ReadFile("../../migrations/" + spec.owner + "/" + spec.file + ".up.sql")
		if err != nil {
			t.Fatal(err)
		}
		base := Migration{Service: spec.owner, Name: spec.name, Version: spec.version, Up: string(raw)}
		if err := validateOwnership(base); err != nil {
			t.Fatal("narrow carrier funding contract rejected", err)
		}
		for _, extra := range []string{
			`SELECT * FROM identity.sessions;`,
			`SELECT * FROM payment.provider_operations;`,
			`UPDATE payment.cash_wallet_funding_facts SET status='CAPTURED';`,
			`GRANT SELECT ON payment.cash_wallet_funding_facts TO PUBLIC;`,
			`SET ROLE planext4u_payment_owner;`,
		} {
			candidate := base
			candidate.Up += "\n" + extra
			if err := validateOwnership(candidate); err == nil {
				t.Fatalf("%s widened carrier source authority: %s", spec.owner, extra)
			}
		}
	}
}

func TestPreferenceErasureMigrationsOnlyReadNarrowForeignAuthority(t *testing.T) {
	for _, spec := range []struct {
		service, name, file string
		version             int64
		forbidden           []string
	}{
		{"notification", "notification_preference_erasure", "000006_notification_preference_erasure.up.sql", 6, []string{
			`SELECT * FROM identity.identities;`,
			`GRANT EXECUTE ON FUNCTION admin.notification_preference_erasure_approved(uuid,text,text,bigint,uuid) TO PUBLIC;`,
			`SET ROLE planext4u_configuration_owner;`,
		}},
		{"notification", "india_notification_preference_erasure", "000007_india_notification_preference_erasure.up.sql", 7, []string{
			`SELECT * FROM identity.identities;`,
			`DELETE FROM configuration.erasure_registry_versions;`,
			`GRANT EXECUTE ON FUNCTION admin.india_notification_preference_erasure_approved(uuid,text,text,bigint,uuid) TO PUBLIC;`,
			`SET ROLE planext4u_identity_owner;`,
		}},
		{"configuration", "notification_preference_erasure_authority", "000019_notification_preference_erasure_authority.up.sql", 19, []string{
			`SELECT * FROM notification.preferences;`,
			`DELETE FROM "notification"."preferences";`,
		}},
	} {
		raw, err := os.ReadFile("../../migrations/" + spec.service + "/" + spec.file)
		if err != nil {
			t.Fatal(err)
		}
		base := Migration{Service: spec.service, Version: spec.version, Name: spec.name, Up: string(raw)}
		if err := validateOwnership(base); err != nil {
			t.Fatal("narrow erasure authority rejected", err)
		}
		for _, extra := range spec.forbidden {
			candidate := base
			candidate.Up += "\n" + extra
			if err := validateOwnership(candidate); err == nil {
				t.Fatalf("migration %s widened foreign authority: %s", spec.name, extra)
			}
		}
	}
}

func TestOrderEmailPublicationMigrationsPreserveOwnership(t *testing.T) {
	for _, spec := range []struct {
		service   string
		version   int64
		name      string
		forbidden []string
	}{
		{"admin", 16, "order_email_template_approval", []string{
			`SELECT * FROM support.tickets;`,
			`DELETE FROM support.tickets;`,
		}},
		{"notification", 11, "order_email_template_publication", []string{
			`SELECT * FROM admin.changes;`,
			`UPDATE admin.changes SET revision=2;`,
			`GRANT EXECUTE ON FUNCTION admin.approved_order_email_template(uuid,text,text,uuid,uuid) TO PUBLIC;`,
		}},
	} {
		file := fmt.Sprintf("../../migrations/%s/%06d_%s.up.sql", spec.service, spec.version, spec.name)
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		base := Migration{Service: spec.service, Version: spec.version, Name: spec.name, Up: string(raw)}
		if err := validateOwnership(base); err != nil {
			t.Fatalf("%s: %v", spec.name, err)
		}
		for _, extra := range spec.forbidden {
			candidate := base
			candidate.Up += "\n" + extra
			if err := validateOwnership(candidate); err == nil {
				t.Fatalf("%s widened foreign authority: %s", spec.name, extra)
			}
		}
	}
}

func TestBEMigrate001FromZeroManifestIsComplete(t *testing.T) {
	t.Parallel()
	migrations, err := Discover("../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	if err := Validate(migrations); err != nil {
		t.Fatal(err)
	}
	if len(migrations) < len(serviceOrder) {
		t.Fatalf("migration count = %d, want at least %d", len(migrations), len(serviceOrder))
	}
	for _, service := range serviceOrder {
		found := false
		for _, migration := range migrations {
			found = found || migration.Service == service
		}
		if !found {
			t.Errorf("missing from-zero migration for %s", service)
		}
	}
}

func TestBEMigrate001RejectsCrossSchemaAndDestructiveUpgrade(t *testing.T) {
	t.Parallel()
	migrations, err := Discover("../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	crossSchema := append([]Migration(nil), migrations...)
	crossSchema = append(crossSchema, Migration{Service: "catalog", Version: 2, Name: "illegal_write", Up: "INSERT INTO identity.identities(id) VALUES ('x');", Down: "SELECT 1", Checksum: strings.Repeat("a", 64)})
	if err := Validate(crossSchema); err == nil || !strings.Contains(err.Error(), "outside its owned schema") {
		t.Fatalf("cross-schema validation error = %v", err)
	}
	destructive := append([]Migration(nil), migrations...)
	destructive = append(destructive, Migration{Service: "catalog", Version: 2, Name: "breaking", Up: "ALTER TABLE catalog.items DROP COLUMN title;", Down: "SELECT 1", Checksum: strings.Repeat("b", 64)})
	if err := Validate(destructive); err == nil || !strings.Contains(err.Error(), "backward-incompatible") {
		t.Fatalf("destructive validation error = %v", err)
	}
}

func TestBEMigrate001DownOrderDropsPlatformRolesLast(t *testing.T) {
	t.Parallel()
	migrations, err := Discover("../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	items := selected(migrations, "all", true)
	if len(items) == 0 || items[len(items)-1].Service != "platform" {
		t.Fatalf("down order = %#v", items)
	}
}

func TestBoundPhotoMigrationsCannotWidenSourceAuthority(t *testing.T) {
	for _, spec := range []struct {
		service, name, file string
		version             int64
	}{
		{"media", "bound_delivery_photo_erasure", "000023_bound_delivery_photo_erasure.up.sql", 23},
		{"media", "bound_delivery_photo_restore", "000024_bound_delivery_photo_restore.up.sql", 24},
		{"admin", "bound_delivery_photo_erasure_approval", "000013_bound_delivery_photo_erasure_approval.up.sql", 13},
	} {
		raw, err := os.ReadFile("../../migrations/" + spec.service + "/" + spec.file)
		if err != nil {
			t.Fatal(err)
		}
		base := Migration{Service: spec.service, Name: spec.name, Version: spec.version, Up: string(raw)}
		if err := validateOwnership(base); err != nil {
			t.Fatal(err)
		}
		for _, extra := range []string{
			`SELECT * FROM identity.sessions;`,
			`UPDATE configuration.admin_permission_cells SET allowed=true;`,
			`DELETE FROM ordering.orders;`,
			`GRANT EXECUTE ON FUNCTION configuration.bound_photo_erasure_admins_current(uuid,text,text,text) TO PUBLIC;`,
			`SET ROLE planext4u_configuration_owner;`,
		} {
			candidate := base
			candidate.Up += "\n" + extra
			if validateOwnership(candidate) == nil {
				t.Fatalf("foreign authority widened: %s", extra)
			}
		}
		base.Version++
		if validateOwnership(base) == nil {
			t.Fatal("exception escaped its exact migration")
		}
	}
}
