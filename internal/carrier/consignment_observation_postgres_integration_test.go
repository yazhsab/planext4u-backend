//go:build integration

package carrier

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/order"
)

func TestPostgresCarrierConsignmentObservationRequiresIsolatedVerification(t *testing.T) {
	const env = "CARRIER_VERIFIED_OBSERVATION_DATABASE_TEST_URL"
	if raw := os.Getenv(env); raw != "" {
		target, err := url.Parse(raw)
		if err != nil || (target.Hostname() != "127.0.0.1" && target.Hostname() != "localhost") || !strings.HasPrefix(target.Path, "/p4u_authority_") {
			t.Fatal("carrier observation fixture requires disposable loopback PostgreSQL")
		}
	}
	ctx, root := integrationfixture.Database(t, env)
	verifierPool := integrationfixture.RuntimePool(t, ctx, root, ConsignmentVerifierRole)
	orderOwner := integrationfixture.RuntimePool(t, ctx, root, "planext4u_ordering_owner")
	transaction := integrationfixture.RuntimePool(t, ctx, root, "planext4u_transaction_runtime")
	admin := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_runtime")
	callback := integrationfixture.RuntimePool(t, ctx, root, "planext4u_carrier_callback_runtime")
	fulfillmentRuntime := integrationfixture.RuntimePool(t, ctx, root, "planext4u_fulfillment_runtime")
	fulfillmentOwner := integrationfixture.RuntimePool(t, ctx, root, "planext4u_fulfillment_owner")
	var isolated bool
	if err := root.QueryRow(ctx, `SELECT NOT r.rolcanlogin AND NOT r.rolinherit AND NOT EXISTS
		(SELECT 1 FROM pg_auth_members m WHERE r.oid IN (m.roleid,m.member,m.grantor)) FROM pg_roles r WHERE r.rolname=$1`,
		ConsignmentVerifierRole).Scan(&isolated); err != nil || !isolated {
		t.Fatalf("verifier role has unsolicited login or membership authority: %v", err)
	}
	checkSQL := func(err error, code string) {
		t.Helper()
		var dbError *pgconn.PgError
		if !errors.As(err, &dbError) || dbError.Code != code {
			t.Fatalf("SQLSTATE %s required, err=%v", code, err)
		}
	}
	scope := order.Scope{TenantID: uuid.NewString(), Country: "IN", CustomerID: uuid.NewString()}
	vendor := uuid.NewString()
	generation := uuid.NewString()
	const authority = "synthetic-independent-consignment"
	if _, err := fulfillmentOwner.Exec(ctx, `INSERT INTO fulfillment.carrier_product_authority_generations
		(tenant_id,country,authority_id,generation_id,activated_at,expires_at)
		VALUES($1,'IN',$2,$3,clock_timestamp()-interval '1 second',clock_timestamp()+interval '1 hour')`,
		scope.TenantID, authority, generation); err != nil {
		t.Fatal(err)
	}
	orders, err := order.NewPostgresService(transaction, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	create := func(consignment string) CustodyRequest {
		t.Helper()
		zero, money := order.Money{Currency: "INR"}, order.Money{Currency: "INR", AmountMinor: 1100}
		key := func() string { return "carrier-verified-order-" + uuid.NewString() }
		snapshot := order.CheckoutSnapshot{
			CheckoutReference: "checkout-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16],
			Lines: []order.LineSnapshot{{VariantID: uuid.NewString(), ItemID: uuid.NewString(), VendorID: vendor, Quantity: 1,
				ItemName: "Synthetic Product", VariantName: "Standard", UnitPrice: money, LineTotal: money, VendorTier: "STANDARD", CommercialRuleSource: "PLAN_DEFAULT"}},
			Address:  order.AddressSnapshot{AddressID: uuid.NewString()},
			Delivery: order.DeliverySnapshot{SlotID: uuid.NewString(), WindowStart: time.Now(), WindowEnd: time.Now().Add(time.Hour), Fee: zero},
			Subtotal: money, Discount: zero, Tax: zero, Fees: zero, ProductTax: zero, ProductTaxTreatment: "INCLUSIVE", PlatformFee: zero,
			PlatformFeeTax: zero, DeliveryFee: zero, MarketplaceCommission: zero, WalletRedemptionLimit: zero, WalletApplied: zero, Total: money,
			PricingPolicyVersion: "synthetic-pricing", CommercialPolicyVersion: "synthetic-terms", ReservationID: uuid.NewString(), PaymentID: uuid.NewString(), PaymentMethod: "RAZORPAY",
		}
		o, _, err := orders.Create(scope, key(), snapshot, true)
		if err != nil {
			t.Fatal(err)
		}
		for _, next := range []order.Status{order.StatusAccepted, order.StatusPacking, order.StatusReadyForHandover} {
			o, _, err = orders.Transition(scope, key(), o.ID, o.Revision, next, "VENDOR", "Synthetic preparation")
			if err != nil {
				t.Fatal(err)
			}
		}
		return CustodyRequest{Scope: ShipmentScope{TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID,
			VendorID: vendor, OrderID: o.ID}, ExpectedRevision: o.Revision, AuthorityID: authority, GenerationID: generation, ConsignmentReference: consignment}
	}

	pub, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	config := ConsignmentEvidenceConfig{Enabled: true, Authorities: []ConsignmentEvidenceAuthority{{
		ID: authority, GenerationID: generation, TenantID: scope.TenantID, Country: scope.Country, VendorID: vendor, VerificationKey: pub,
	}}}
	service, err := NewConsignmentObservationService(config, verifierPool, time.Now)
	if err != nil || service.Ready(ctx) != nil {
		t.Fatalf("isolated consignment verifier unavailable: %v", err)
	}
	wrongRole, err := NewConsignmentObservationService(config, transaction, time.Now)
	if err != nil || !errors.Is(wrongRole.Ready(ctx), ErrUnavailable) {
		t.Fatal("ordinary Transaction runtime qualified as the isolated verifier")
	}
	disabled, err := NewConsignmentObservationService(ConsignmentEvidenceConfig{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := disabled.Record(ctx, CustodyRequest{}, SignedConsignmentEvidence{}); !errors.Is(err, ErrDisabled) {
		t.Fatal("verifier did not default off")
	}

	first := create("legacy-owner-consignment")
	fresh := create("isolated-witness-consignment")
	var now time.Time
	if err := root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		t.Fatal(err)
	}
	recordDigest := strings.Repeat("a", 64)
	keyDigest := sha256.Sum256(pub)
	keyHex := hex.EncodeToString(keyDigest[:])
	sign := func(request CustodyRequest, evidenceRef, record string, issued, expires time.Time) SignedConsignmentEvidence {
		t.Helper()
		s := request.Scope
		body, err := json.Marshal(ConsignmentEvidencePayload{
			Kind: VerifiedProductConsignment, TenantID: s.TenantID, Country: s.Country, CustomerID: s.CustomerID, VendorID: s.VendorID,
			OrderID: s.OrderID, ShipmentID: s.ShipmentID, OrderingRevision: request.ExpectedRevision, AuthorityID: request.AuthorityID,
			GenerationID: request.GenerationID, ConsignmentReference: request.ConsignmentReference, EvidenceReference: evidenceRef,
			ProviderRecordSHA256: record, IssuedAt: issued.UTC().Format(time.RFC3339Nano), ExpiresAt: expires.UTC().Format(time.RFC3339Nano),
		})
		if err != nil {
			t.Fatal(err)
		}
		signed := ed25519.Sign(private, ConsignmentEvidenceSigningBytes(request.AuthorityID, request.GenerationID, body))
		return SignedConsignmentEvidence{AuthorityID: request.AuthorityID, GenerationID: request.GenerationID, Body: body, Signature: hex.EncodeToString(signed)}
	}
	const evidenceRef = "verified-synthetic-observation"
	initial := sign(fresh, evidenceRef, recordDigest, now.Add(-time.Second), now.Add(time.Minute))
	tampered := initial
	tampered.Signature = strings.Repeat("0", ed25519.SignatureSize*2)
	if _, err := service.Record(ctx, fresh, tampered); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("forged proof supplied a database observation: %v", err)
	}
	stale := sign(fresh, evidenceRef, recordDigest, now.Add(-2*time.Minute), now.Add(-time.Minute))
	if _, err := service.Record(ctx, fresh, stale); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expired bridge proof supplied a database observation: %v", err)
	}
	original, err := service.Record(ctx, fresh, initial)
	if err != nil || original.ID == "" || original.Replayed {
		t.Fatalf("isolated signed observation: %v", err)
	}
	replay, err := service.Record(ctx, fresh, initial)
	if err != nil || !replay.Replayed || replay.ID != original.ID || !replay.ObservedAt.Equal(original.ObservedAt) {
		t.Fatalf("original signed observation replay changed: %v", err)
	}
	renewed := sign(fresh, evidenceRef, recordDigest, now.Add(-500*time.Millisecond), now.Add(90*time.Second))
	refresh, err := service.Record(ctx, fresh, renewed)
	if err != nil || refresh.Replayed || refresh.ID == original.ID {
		t.Fatalf("fresh signature on identical stable provider evidence: %v", err)
	}
	misbound := sign(fresh, evidenceRef, strings.Repeat("b", 64), now.Add(-500*time.Millisecond), now.Add(90*time.Second))
	if _, err := service.Record(ctx, fresh, misbound); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed provider record reused the immutable evidence identity: %v", err)
	}
	changedKey, changedSigningKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	otherConfig := ConsignmentEvidenceConfig{Enabled: true, Authorities: []ConsignmentEvidenceAuthority{config.Authorities[0]}}
	otherConfig.Authorities[0].VerificationKey = changedKey
	otherKeyService, err := NewConsignmentObservationService(otherConfig, verifierPool, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	changedSignature := initial
	changedSignature.Signature = hex.EncodeToString(ed25519.Sign(changedSigningKey,
		ConsignmentEvidenceSigningBytes(authority, generation, initial.Body)))
	if _, err := otherKeyService.Record(ctx, fresh, changedSignature); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed Ed25519 key reused the same provider generation/evidence: %v", err)
	}

	base := []any{scope.TenantID, scope.Country, scope.CustomerID, vendor, fresh.Scope.OrderID, nil, fresh.ExpectedRevision,
		authority, generation, fresh.ConsignmentReference, evidenceRef, recordDigest, keyHex, strings.Repeat("c", 64), now.Add(-time.Second), now.Add(time.Minute)}
	const procedure = `SELECT observation_id FROM ordering.record_verified_carrier_consignment_observation($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)`
	for _, caller := range []struct {
		role string
		run  func() error
	}{
		{"admin", func() error { _, err := admin.Exec(ctx, procedure, base...); return err }},
		{"transaction", func() error { _, err := transaction.Exec(ctx, procedure, base...); return err }},
		{"callback", func() error { _, err := callback.Exec(ctx, procedure, base...); return err }},
	} {
		t.Run(caller.role, func(t *testing.T) { checkSQL(caller.run(), "42501") })
	}
	_, err = verifierPool.Exec(ctx, `SELECT 1 FROM ordering.carrier_consignment_verified_observations LIMIT 1`)
	checkSQL(err, "42501")
	_, err = orderOwner.Exec(ctx, `DELETE FROM ordering.carrier_consignment_verified_observations WHERE id=$1`, original.ID)
	checkSQL(err, "23514")

	const read = `SELECT observation_id::text,evidence_reference,attestation_sha256,issued_at,expires_at
		FROM ordering.lock_verified_carrier_consignment_observation($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`
	terms := []any{nil, scope.TenantID, scope.Country, scope.CustomerID, vendor, fresh.Scope.OrderID, nil, fresh.ExpectedRevision,
		authority, generation, fresh.ConsignmentReference, recordDigest, keyHex}
	var chosen, observedEvidence, attestation string
	var issued, expires time.Time
	if err := orderOwner.QueryRow(ctx, read, terms...).Scan(&chosen, &observedEvidence, &attestation, &issued, &expires); err != nil ||
		chosen != refresh.ID || observedEvidence != evidenceRef {
		t.Fatalf("exact stable maker terms did not select latest isolated observation: %v", err)
	}
	_, err = admin.Exec(ctx, read, terms...)
	checkSQL(err, "42501")
	terms[12] = strings.Repeat("1", 64)
	if err := orderOwner.QueryRow(ctx, read, terms...).Scan(&chosen, &observedEvidence, &attestation, &issued, &expires); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("wrong key supplied source evidence: %v", err)
	}
	terms[12] = keyHex
	var shortStart time.Time
	if err := root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&shortStart); err != nil {
		t.Fatal(err)
	}
	shortEnd := shortStart.Add(2 * time.Second)
	short, err := service.Record(ctx, fresh, sign(fresh, evidenceRef, recordDigest, shortStart.Add(-time.Second), shortEnd))
	if err != nil {
		t.Fatalf("short-lived independent observation: %v", err)
	}
	if _, err := root.Exec(ctx, `SELECT pg_sleep(GREATEST(0,extract(epoch FROM ($1::timestamptz-clock_timestamp())))+0.01)`, shortEnd); err != nil {
		t.Fatal(err)
	}
	terms[0] = short.ID
	if err := orderOwner.QueryRow(ctx, read, terms...).Scan(&chosen, &observedEvidence, &attestation, &issued, &expires); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("database owner could consume expired verified observation: %v", err)
	}
	terms[0] = nil
	if err := orderOwner.QueryRow(ctx, read, terms...).Scan(&chosen, &observedEvidence, &attestation, &issued, &expires); err != nil || chosen != refresh.ID {
		t.Fatalf("latest eligible observation did not survive expired replacement: %v", err)
	}

	const approved = `INSERT INTO ordering.carrier_product_custody_authorizations
		(id,tenant_id,country,customer_identity_id,vendor_identity_id,order_id,ordering_revision,authority_id,generation_id,
		 consignment_reference,approved_by,attestation_sha256,approved_at,expires_at)
		VALUES($1,$2,'IN',$3,$4,$5,$6,$7,$8,$9,$10,$11,clock_timestamp(),$12)`
	legacyApproval, reviewer := uuid.NewString(), uuid.NewString()
	if _, err := orderOwner.Exec(ctx, approved, legacyApproval, scope.TenantID, scope.CustomerID, vendor, first.Scope.OrderID, first.ExpectedRevision,
		authority, generation, first.ConsignmentReference, reviewer, strings.Repeat("d", 64), now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	source := []any{scope.TenantID, "IN", scope.CustomerID, vendor, first.Scope.OrderID, nil, first.ExpectedRevision,
		authority, generation, first.ConsignmentReference}
	var count int
	if err := fulfillmentRuntime.QueryRow(ctx, `SELECT count(*) FROM ordering.verify_carrier_product_custody($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
		source...).Scan(&count); err != nil || count != 1 {
		t.Fatalf("legacy test approval did not meet its original boundary: count=%d err=%v", count, err)
	}
	if err := fulfillmentOwner.QueryRow(ctx, `SELECT count(*) FROM ordering.lock_verified_carrier_binding_source($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
		source...).Scan(&count); err != nil || count != 0 {
		t.Fatalf("legacy approval crossed production binding gate: count=%d err=%v", count, err)
	}
	if err := transaction.QueryRow(ctx, `SELECT count(*) FROM ordering.find_approved_vendor_carrier_consignment($1,'IN',$2,$3,NULL,$4,$5)`,
		scope.TenantID, vendor, first.Scope.OrderID, first.ExpectedRevision, legacyApproval).Scan(&count); err != nil || count != 0 {
		t.Fatalf("legacy approval crossed vendor lookup gate: count=%d err=%v", count, err)
	}

	// Inspect the reservation trigger with genuine verified evidence. This
	// test deliberately stops before any executable Admin approval.
	const reserve = `INSERT INTO ordering.carrier_consignment_evidence_reservations
		(tenant_id,country,customer_identity_id,vendor_identity_id,order_id,ordering_revision,authority_id,generation_id,
		consignment_reference,evidence_reference,provider_record_sha256,verification_key_sha256,attestation_sha256,issued_at,expires_at,verified_observation_id)
		VALUES($1,'IN',$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15) RETURNING id::text`
	bound := []any{scope.TenantID, scope.CustomerID, vendor, fresh.Scope.OrderID, fresh.ExpectedRevision, authority, generation,
		fresh.ConsignmentReference, evidenceRef, recordDigest, keyHex, attestation, issued, expires, nil}
	_, err = orderOwner.Exec(ctx, reserve, bound...)
	checkSQL(err, "23514")
	bound[14] = refresh.ID
	bound[11] = strings.Repeat("f", 64)
	_, err = orderOwner.Exec(ctx, reserve, bound...)
	checkSQL(err, "23514")
	bound[11] = attestation
	var reserved string
	if err := orderOwner.QueryRow(ctx, reserve, bound...).Scan(&reserved); err != nil || reserved == "" {
		t.Fatalf("matching isolated witness did not reserve: %v", err)
	}
	if _, err := fulfillmentOwner.Exec(ctx, `UPDATE fulfillment.carrier_product_authority_generations SET revoked_at=clock_timestamp()
		WHERE tenant_id=$1 AND country='IN' AND authority_id=$2 AND generation_id=$3`, scope.TenantID, authority, generation); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Record(ctx, fresh, initial); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoked provider generation still supplied signed observation: %v", err)
	}
	if err := orderOwner.QueryRow(ctx, read, terms...).Scan(&chosen, &observedEvidence, &attestation, &issued, &expires); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("revoked provider generation still supplied owner evidence: %v", err)
	}
}
