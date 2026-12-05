//go:build integration

package order_test

import (
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/order"
)

func TestPostgresCarrierConsignmentReservationsArePrivateImmutableAndExact(t *testing.T) {
	const env = "CARRIER_CONSIGNMENT_RESERVATION_DATABASE_TEST_URL"
	if raw := os.Getenv(env); raw != "" {
		target, err := url.Parse(raw)
		if err != nil || (target.Hostname() != "127.0.0.1" && target.Hostname() != "localhost") || !strings.HasPrefix(target.Path, "/p4u_authority_") {
			t.Fatal("carrier reservation fixture requires disposable loopback PostgreSQL")
		}
	}
	ctx, root := integrationfixture.DatabaseBeforeVersion(t, env, "ordering", 26)
	runtime := integrationfixture.RuntimePool(t, ctx, root, "planext4u_ordering_runtime")
	owner := integrationfixture.RuntimePool(t, ctx, root, "planext4u_ordering_owner")
	admin := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_runtime")
	callback := integrationfixture.RuntimePool(t, ctx, root, "planext4u_carrier_callback_runtime")
	svc, err := order.NewPostgresService(runtime, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	expectSQL := func(err error, code string) {
		t.Helper()
		var dbError *pgconn.PgError
		if !errors.As(err, &dbError) || dbError.Code != code {
			t.Fatalf("SQLSTATE %s required, err=%v", code, err)
		}
	}
	key := func() string { return "carrier-reservation-" + uuid.NewString() }
	scope := order.Scope{TenantID: uuid.NewString(), Country: "IN", CustomerID: uuid.NewString()}
	vendor, other := uuid.NewString(), uuid.NewString()
	generation := uuid.NewString()
	const authority = "synthetic-carrier-reservations"
	create := func(vendors ...string) order.Order {
		t.Helper()
		zero := order.Money{Currency: "INR"}
		unit := order.Money{AmountMinor: 1000, Currency: "INR"}
		total := order.Money{AmountMinor: int64(len(vendors)) * unit.AmountMinor, Currency: "INR"}
		snapshot := order.CheckoutSnapshot{
			CheckoutReference: "checkout-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16],
			Address:           order.AddressSnapshot{AddressID: uuid.NewString()},
			Delivery:          order.DeliverySnapshot{SlotID: uuid.NewString(), WindowStart: time.Now(), WindowEnd: time.Now().Add(time.Hour), Fee: zero},
			Subtotal:          total, Discount: zero, Tax: zero, Fees: zero, ProductTax: zero, ProductTaxTreatment: "INCLUSIVE",
			PlatformFee: zero, PlatformFeeTax: zero, DeliveryFee: zero, MarketplaceCommission: zero, WalletRedemptionLimit: zero, WalletApplied: zero, Total: total,
			PricingPolicyVersion: "synthetic-pricing", CommercialPolicyVersion: "synthetic-terms",
			ReservationID: uuid.NewString(), PaymentID: uuid.NewString(), PaymentMethod: "RAZORPAY",
		}
		for _, subject := range vendors {
			snapshot.Lines = append(snapshot.Lines, order.LineSnapshot{VariantID: uuid.NewString(), ItemID: uuid.NewString(), VendorID: subject,
				ItemName: "Synthetic product", VariantName: "Standard", Quantity: 1, UnitPrice: unit, LineTotal: unit,
				VendorTier: "STANDARD", CommercialRuleSource: "PLAN_DEFAULT"})
		}
		value, _, err := svc.Create(scope, key(), snapshot, true)
		if err != nil {
			t.Fatal(err)
		}
		for _, next := range []order.Status{order.StatusAccepted, order.StatusPacking, order.StatusReadyForHandover} {
			if len(vendors) == 1 {
				value, _, err = svc.Transition(scope, key(), value.ID, value.Revision, next, "VENDOR", "Synthetic preparation")
			} else {
				part, found := order.FindVendorShipment(value, vendors[0])
				if !found {
					t.Fatal("merchant shipment absent")
				}
				value, _, err = svc.TransitionShipment(scope, key(), value.ID, part.ID, part.Revision, next, "VENDOR", "Synthetic preparation")
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		return value
	}
	single := create(vendor)
	mixed := create(vendor, other)
	part, found := order.FindVendorShipment(mixed, vendor)
	if !found || part.Status != order.StatusReadyForHandover {
		t.Fatal("missing exact prepared merchant partition")
	}

	// Direct owner inserts below exercise schema constraints only. This
	// fixture has no provider reader or executable governance approval.
	const insert = `INSERT INTO ordering.carrier_consignment_evidence_reservations
		(id,tenant_id,country,customer_identity_id,vendor_identity_id,order_id,shipment_id,ordering_revision,authority_id,
		 generation_id,consignment_reference,evidence_reference,provider_record_sha256,attestation_sha256,verification_key_sha256,
		 issued_at,expires_at,reserved_at)
		VALUES($1,$2,'IN',$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,clock_timestamp()-interval '1 hour')
		RETURNING id::text,reserved_at`
	var now time.Time
	if err := root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		t.Fatal(err)
	}
	args := func(orderID string, shipment any, revision int64, consignment, evidence string) []any {
		return []any{uuid.NewString(), scope.TenantID, scope.CustomerID, vendor, orderID, shipment, revision, authority, generation,
			consignment, evidence, strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64),
			now.Add(-time.Second), now.Add(time.Minute)}
	}
	one := args(single.ID, nil, single.Revision, "consignment-one", "receipt-one")
	for _, caller := range []struct {
		role    string
		attempt func() error
	}{
		{"Ordering runtime", func() error { _, err := runtime.Exec(ctx, insert, one...); return err }},
		{"Admin runtime", func() error { _, err := admin.Exec(ctx, insert, one...); return err }},
		{"callback runtime", func() error { _, err := callback.Exec(ctx, insert, one...); return err }},
	} {
		t.Run(caller.role, func(t *testing.T) { expectSQL(caller.attempt(), "42501") })
	}
	var count int
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM ordering.carrier_product_custody_authorizations`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("reservation phase created an executable approval: count=%d err=%v", count, err)
	}

	writing, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer writing.Rollback(ctx)
	var reservation string
	var reservedAt time.Time
	if err := writing.QueryRow(ctx, insert, one...).Scan(&reservation, &reservedAt); err != nil {
		t.Fatalf("scoped owner reservation: %v", err)
	}
	if reservation == one[0] || reservedAt.Before(now) || !reservedAt.Before(now.Add(time.Minute)) {
		t.Fatal("owner reservation used caller-selected identifier or timestamp")
	}
	_, err = owner.Exec(ctx, insert, one...)
	expectSQL(err, "55P03")
	if err := writing.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	sameSource := args(single.ID, nil, single.Revision, "different-consignment", "different-receipt")
	_, err = owner.Exec(ctx, insert, sameSource...)
	expectSQL(err, "23505")
	sameConsignment := args(mixed.ID, part.ID, part.Revision, "consignment-one", "another-receipt")
	_, err = owner.Exec(ctx, insert, sameConsignment...)
	expectSQL(err, "23505")
	sameEvidence := args(mixed.ID, part.ID, part.Revision, "another-consignment", "receipt-one")
	_, err = owner.Exec(ctx, insert, sameEvidence...)
	expectSQL(err, "23505")

	two := args(mixed.ID, part.ID, part.Revision, "consignment-two", "receipt-two")
	mutate := func(index int, value any, expected string) {
		t.Helper()
		changed := append([]any(nil), two...)
		changed[index] = value
		_, err := owner.Exec(ctx, insert, changed...)
		expectSQL(err, expected)
	}
	mutate(1, uuid.NewString(), "23514")
	mutate(2, uuid.NewString(), "23514")
	mutate(3, other, "23514")
	mutate(5, nil, "23514")
	mutate(6, part.Revision+1, "23514")
	mutate(13, strings.Repeat("0", 64), "23514")
	mutate(14, now.Add(-2*time.Hour), "23514")
	mutate(15, now, "23514")
	mutate(15, now.Add(6*time.Minute), "23514")
	var otherReservation string
	var otherReservedAt time.Time
	if err := owner.QueryRow(ctx, insert, two...).Scan(&otherReservation, &otherReservedAt); err != nil {
		t.Fatalf("exact current merchant shipment: %v", err)
	}
	_, err = owner.Exec(ctx, `UPDATE ordering.carrier_consignment_evidence_reservations SET evidence_reference='changed' WHERE id=$1`, reservation)
	expectSQL(err, "23514")
	_, err = owner.Exec(ctx, `DELETE FROM ordering.carrier_consignment_evidence_reservations WHERE id=$1`, reservation)
	expectSQL(err, "23514")

	// A synthetic standalone Order-owner row is used only to exercise
	// linkage integrity. It does not prove a valid Admin decision.
	const approvalInsert = `INSERT INTO ordering.carrier_product_custody_authorizations
		(id,tenant_id,country,customer_identity_id,vendor_identity_id,order_id,ordering_revision,authority_id,generation_id,
		 consignment_reference,approved_by,attestation_sha256,approved_at,expires_at)
		VALUES($1,$2,'IN',$3,$4,$5,$6,$7,$8,$9,$10,$11,clock_timestamp(),$12)`
	requester, approver, approval := uuid.NewString(), uuid.NewString(), uuid.NewString()
	if _, err := owner.Exec(ctx, approvalInsert, approval, scope.TenantID, scope.CustomerID, vendor, single.ID, single.Revision,
		authority, generation, "consignment-one", approver, strings.Repeat("b", 64), now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	const link = `INSERT INTO ordering.carrier_consignment_governance_receipts
		(change_id,reservation_id,approval_id,requested_by,approved_by,recorded_at)
		VALUES($1,$2,$3,$4,$5,clock_timestamp()-interval '1 hour') RETURNING recorded_at`
	change := "change-" + strings.Repeat("a", 64)
	_, err = admin.Exec(ctx, link, change, reservation, approval, requester, approver)
	expectSQL(err, "42501")
	_, err = owner.Exec(ctx, link, change, otherReservation, approval, requester, approver)
	expectSQL(err, "23514")
	_, err = owner.Exec(ctx, link, change, reservation, approval, approver, approver)
	expectSQL(err, "23514")
	_, err = owner.Exec(ctx, link, change, reservation, approval, requester, uuid.NewString())
	expectSQL(err, "23514")
	var recorded time.Time
	if err := owner.QueryRow(ctx, link, change, reservation, approval, requester, approver).Scan(&recorded); err != nil || recorded.Before(reservedAt) {
		t.Fatalf("exact synthetic provenance linkage: %v", err)
	}
	_, err = owner.Exec(ctx, `TRUNCATE ordering.carrier_consignment_governance_receipts`)
	expectSQL(err, "23514")

	migrations := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if migrations == "" {
		migrations = "../../migrations"
	}
	down, err := os.ReadFile(filepath.Join(migrations, "ordering", "000025_carrier_consignment_evidence_reservations.down.sql"))
	if err != nil {
		t.Fatal(err)
	}
	tx, err := root.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	_, err = tx.Exec(ctx, string(down))
	expectSQL(err, "P0001")
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
}
