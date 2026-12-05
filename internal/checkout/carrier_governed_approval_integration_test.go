//go:build integration

package checkout

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/adminpolicy"
	"github.com/yazhsab/planext4u-backend/internal/carrier"
	"github.com/yazhsab/planext4u-backend/internal/gateway"
	"github.com/yazhsab/planext4u-backend/internal/identity"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/vendorqueue"
	"github.com/yazhsab/planext4u-backend/internal/walletcash"
)

func TestPostgresGovernedCarrierConsignmentUsesVerifiedEvidenceAndPaidCheckout(t *testing.T) {
	testGovernedCarrierCheckout(t, "CARRIER_GOVERNED_APPROVAL_DATABASE_TEST_URL", 0, 0, false)
}

func TestPostgresCarrierCheckoutFundingUsesOriginalPointsCashAndHostedAuthority(t *testing.T) {
	for _, variant := range []struct {
		name         string
		points, cash int64
	}{
		{"points-and-hosted", 400, 0},
		{"cash-and-hosted", 0, 8000},
		{"points-cash-and-hosted", 400, 8000},
		{"points-only", 20000, 0},
		{"cash-only", 0, 20000},
		{"points-and-cash", 400, 19600},
	} {
		for _, multi := range []bool{false, true} {
			name := "singleton/" + variant.name
			points, cash := variant.points, variant.cash
			if multi {
				name = "multi-merchant/" + variant.name
				if points+cash == 20000 {
					if cash > 0 {
						cash += 10000
					} else {
						points += 10000
					}
				}
			}
			t.Run(name, func(t *testing.T) {
				testGovernedCarrierCheckout(t, "CARRIER_CHECKOUT_FUNDING_DATABASE_TEST_URL", points, cash, multi)
			})
		}
	}
}

func testGovernedCarrierCheckout(t *testing.T, env string, points, cashMinor int64, multi bool, options ...carrierCheckoutTestOptions) {
	t.Helper()
	var option carrierCheckoutTestOptions
	if len(options) == 1 {
		option = options[0]
	}
	if raw := os.Getenv(env); raw != "" {
		target, err := url.Parse(raw)
		if err != nil || (target.Hostname() != "127.0.0.1" && target.Hostname() != "localhost") || !strings.HasPrefix(target.Path, "/p4u_authority_") {
			t.Fatal("governed carrier fixture requires a disposable loopback database")
		}
	}
	ctx, root := integrationfixture.Database(t, env)
	transaction := integrationfixture.RuntimePool(t, ctx, root, "planext4u_transaction_runtime")
	admin := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_runtime")
	fulfillmentOwner := integrationfixture.RuntimePool(t, ctx, root, "planext4u_fulfillment_owner")
	verifierPool := integrationfixture.RuntimePool(t, ctx, root, carrier.ConsignmentVerifierRole)
	quoteTTL := option.quoteTTL
	if quoteTTL <= 0 {
		quoteTTL = 10 * time.Minute
	}
	f := newPGPlaceFixtureAt(t, root, transaction, time.Now().UTC().Truncate(time.Microsecond), 0, quoteTTL)
	f.service.deps.RequirePointConsent = points > 0
	key := func() string { return "governed-carrier-" + uuid.NewString() }
	if points > 0 {
		if _, _, err := f.points.Credit(walletScope(f.scope), key(), "FIXTURE", key(), points, f.clock().Add(24*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	if multi {
		second := f.cart.value.Items[0]
		second.ItemID, second.VariantID, second.VendorID = uuid.NewString(), uuid.NewString(), uuid.NewString()
		second.Quantity, second.LineTotal.AmountMinor = 1, second.UnitPrice.AmountMinor
		f.cart.value.Items = append(f.cart.value.Items, second)
		f.cart.value.Subtotal.AmountMinor += second.LineTotal.AmountMinor
		f.cart.value.Total = f.cart.value.Subtotal
		if _, err := root.Exec(ctx, `INSERT INTO inventory.stock(tenant_id,country,variant_id,available_quantity,revision,updated_at)
            VALUES($1,'IN',$2,10,1,$3)`, f.scope.TenantID, second.VariantID, f.clock()); err != nil {
			t.Fatal(err)
		}
	}
	if option.configureCart != nil {
		option.configureCart(f)
	}
	var cash *walletcash.Service
	var fundingPayment string
	if cashMinor > 0 {
		cash = integrationfixture.CashWallet(t, ctx, root, f.payments, f.clock)
		f.service.deps.CashWallet = cash
		f.service.deps.Payers = refillReviewPayer(func(context.Context, Scope) (payment.Payer, error) {
			return payment.Payer{Name: "Synthetic carrier customer", Email: "carrier@example.test"}, nil
		})
		topup, _, err := cash.CreateTopup(ctx, cashScope(f.scope), key(), walletcash.TopupRequest{
			AmountMinor: 40000, Currency: "INR", PaymentMethod: payment.MethodRazorpay})
		if err != nil || topup.Payment == nil {
			t.Fatalf("actual carrier Cash Wallet funding: %v", err)
		}
		fundingPayment = topup.Payment.ID
		f.capture(t, *topup.Payment)
		if count, err := f.payments.ProcessOutcomes(ctx, 1, func(ctx context.Context, _ string, paid payment.Payment) error {
			return cash.ApplyProviderOutcome(ctx, paid)
		}); err != nil || count != 1 {
			t.Fatalf("actual carrier wallet capture acknowledgement: %d %v", count, err)
		}
	}
	quote, _, err := f.service.Quote(ctx, f.scope, key(), QuoteRequest{CartRevision: 1, AddressID: f.quote.Address.ID,
		DeliverySlot: f.quote.Delivery.ID, WalletPoints: points, CashWalletMinor: cashMinor})
	if err != nil {
		t.Fatal(err)
	}
	method, initialStatus := payment.MethodRazorpay, order.StatusPendingPayment
	if quote.Total.AmountMinor == 0 {
		method, initialStatus = payment.MethodWallet, order.StatusPlaced
	}
	placed, _, err := f.service.Place(ctx, f.scope, key(), quote.ID, method)
	if err != nil || len(placed.Order.Shipments) != map[bool]int{false: 0, true: 2}[multi] || placed.Order.Status != initialStatus {
		t.Fatalf("exact funded singleton checkout was not placed: %v", err)
	}
	if points > 0 && (placed.WalletDebit == nil || placed.WalletDebit.DeltaPoints != -points) {
		t.Fatal("original point debit was not conserved")
	}
	if cashMinor > 0 && (placed.CashWalletDebit == nil || placed.CashWalletDebit.DeltaMinor != -cashMinor) {
		t.Fatal("original cash debit was not conserved")
	}
	if method != payment.MethodWallet {
		f.capture(t, placed.Payment)
		if n, err := f.payments.ProcessOutcomes(ctx, 1, f.service.ApplyProviderOutcome); err != nil || n != 1 {
			t.Fatalf("native capture outcome was not acknowledged: %d %v", n, err)
		}
	}
	if n, err := f.service.RecoverPayments(ctx, 1); err != nil || n != 1 {
		t.Fatalf("captured checkout was not recovered: %d %v", n, err)
	}
	buyer := orderScope(f.scope)
	current, err := f.orders.Get(buyer, placed.Order.ID)
	if err != nil {
		t.Fatal(err)
	}
	vendor := quote.Items[0].VendorID
	shipmentID := ""
	for _, stage := range []order.Status{order.StatusAccepted, order.StatusPacking, order.StatusReadyForHandover} {
		if multi {
			part, found := order.FindVendorShipment(current, vendor)
			if !found {
				t.Fatal("missing exact merchant partition")
			}
			shipmentID = part.ID
			current, _, err = f.orders.TransitionShipment(buyer, key(), current.ID, part.ID, part.Revision, stage, "VENDOR", "Synthetic packed merchant shipment")
		} else {
			current, _, err = f.orders.Transition(buyer, key(), current.ID, current.Revision, stage, "VENDOR", "Synthetic packed merchant order")
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	revision := current.Revision
	if multi {
		part, _ := order.FindVendorShipment(current, vendor)
		revision = part.Revision
	}
	tenant, country := f.scope.TenantID, f.scope.Country
	generation := carrier.ProviderGeneration{AuthorityID: "governed-synthetic-carrier", GenerationID: uuid.NewString(), TenantID: tenant, Country: country}
	if _, err := fulfillmentOwner.Exec(ctx, `INSERT INTO fulfillment.carrier_product_authority_generations
		(tenant_id,country,authority_id,generation_id,activated_at,expires_at)
		VALUES($1,$2,$3,$4,clock_timestamp()-interval '1 second',clock_timestamp()+interval '1 hour')`, tenant, country, generation.AuthorityID, generation.GenerationID); err != nil {
		t.Fatal(err)
	}
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := root.Exec(ctx, statement, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'fixture',$1,clock_timestamp())`, vendor, tenant)
	exec(`INSERT INTO identity.identity_roles(identity_id,role,granted_at) VALUES($1,'VENDOR',clock_timestamp())`, vendor)
	exec(`INSERT INTO supply.vendor_applications(id,tenant_id,country,vendor_identity_id,revision,status,business_name,business_type,contact_name,verified,created_at,updated_at)
		VALUES(gen_random_uuid(),$1,$2,$3,1,'APPROVED','Synthetic vendor','PRODUCT','Synthetic contact',true,clock_timestamp(),clock_timestamp())`, tenant, country, vendor)
	fundingProof := `SELECT capture_sha256,funding_version FROM ordering.verify_carrier_product_funding($1,$2,$3,$4,$5,$6,$7,$8,$9)`
	proofArgs := []any{tenant, country, f.scope.CustomerID, current.ID, placed.Payment.ID, placed.Payment.OrderReference,
		string(method), placed.Payment.Amount.AmountMinor, placed.Payment.Amount.Currency}
	var originalProof, proofVersion string
	checkStableProof := func() {
		t.Helper()
		var proof, version string
		if err := fulfillmentOwner.QueryRow(ctx, fundingProof, proofArgs...).Scan(&proof, &version); err != nil ||
			len(proof) != 64 || proof != originalProof || version != proofVersion {
			t.Fatalf("original purchase funding proof changed: %s %v", version, err)
		}
	}
	if err := fulfillmentOwner.QueryRow(ctx, fundingProof, proofArgs...).Scan(&originalProof, &proofVersion); err != nil || len(originalProof) != 64 {
		t.Fatalf("original purchase funding proof unavailable: %v", err)
	}
	wantVersion := "hosted-capture-v1"
	if points > 0 || cashMinor > 0 {
		wantVersion = "checkout-tender-v1"
	}
	if proofVersion != wantVersion {
		t.Fatal("wrong original funding proof generation", proofVersion)
	}
	if _, err := transaction.Exec(ctx, fundingProof, proofArgs...); err == nil {
		t.Fatal("ordinary Transaction could invoke the private funding verifier")
	}
	for _, index := range []int{0, 2, 3, 4} {
		foreign := append([]any(nil), proofArgs...)
		foreign[index] = uuid.NewString()
		var count int
		if err := fulfillmentOwner.QueryRow(ctx, `SELECT count(*) FROM ordering.verify_carrier_product_funding($1,$2,$3,$4,$5,$6,$7,$8,$9)`, foreign...).Scan(&count); err != nil || count != 0 {
			t.Fatalf("foreign funding scope accepted at index %d: %d %v", index, count, err)
		}
	}
	if points > 0 {
		if _, _, err := f.points.Redeem(walletScope(f.scope), key(), "unrelated-carrier-points-"+uuid.NewString(), 100); err != nil {
			t.Fatal(err)
		}
		checkStableProof()
	}
	if cash != nil {
		pending, _, err := cash.CreateTopup(ctx, cashScope(f.scope), key(), walletcash.TopupRequest{
			AmountMinor: 1000, Currency: "INR", PaymentMethod: payment.MethodRazorpay})
		if err != nil || pending.Payment == nil {
			t.Fatalf("unrelated pending funding: %v", err)
		}
		checkStableProof()
		f.capture(t, *pending.Payment)
		if count, err := f.payments.ProcessOutcomes(ctx, 1, func(ctx context.Context, _ string, paid payment.Payment) error {
			return cash.ApplyProviderOutcome(ctx, paid)
		}); err != nil || count != 1 {
			t.Fatalf("unrelated captured funding: %d %v", count, err)
		}
		reservation, _, err := cash.Reserve(ctx, cashScope(f.scope), key(), walletcash.Source{Kind: "CATALOG", ID: "unrelated-" + uuid.NewString()},
			payment.Money{AmountMinor: 1000, Currency: "INR"})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := cash.Commit(ctx, cashScope(f.scope), key(), reservation.ID); err != nil {
			t.Fatal(err)
		}
		if _, _, err := cash.Reserve(ctx, cashScope(f.scope), key(), walletcash.Source{Kind: "CATALOG", ID: "unrelated-hold-" + uuid.NewString()},
			payment.Money{AmountMinor: 500, Currency: "INR"}); err != nil {
			t.Fatal(err)
		}
		checkStableProof()
	}
	if points > 0 || cashMinor > 0 {
		checkFundingMutationBlocked := func(label, statement string, args ...any) {
			t.Helper()
			tx, err := root.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			if _, err := tx.Exec(ctx, statement, args...); err != nil {
				t.Fatalf("synthetic %s mutation: %v", label, err)
			}
			if _, err := tx.Exec(ctx, `SET LOCAL ROLE planext4u_fulfillment_owner`); err != nil {
				t.Fatal(err)
			}
			var count int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM ordering.verify_carrier_product_funding($1,$2,$3,$4,$5,$6,$7,$8,$9)`, proofArgs...).Scan(&count); err != nil || count != 0 {
				t.Fatalf("%s did not block original funding: %d %v", label, count, err)
			}
		}
		checkFundingMutationBlocked("changed purchase consent", `UPDATE commerce.checkout_place_intents SET authorized_terms=authorized_terms-CASE WHEN $2::boolean THEN 'PointAuthorizationVersion' ELSE 'CashAuthorizationVersion' END
            WHERE tenant_id=$1`, tenant, points > 0)
		checkFundingMutationBlocked("unknown checkout progress", `UPDATE commerce.checkout_place_intents SET progress=progress||'{"unexpected_effect":"unverified"}'::jsonb WHERE tenant_id=$1`, tenant)
		checkFundingMutationBlocked("changed original snapshot", `UPDATE commerce.checkout_commands SET response_payload=jsonb_set(response_payload,'{order,snapshot,cart_revision}','999') WHERE tenant_id=$1 AND command_type='PLACE'`, tenant)
		if cash != nil {
			checkFundingMutationBlocked("unreconciled funding", `UPDATE wallet.cash_topup_intents SET state='REQUIRES_REVIEW' WHERE payment_id=$1`, fundingPayment)
			checkFundingMutationBlocked("pending funding refund", `UPDATE payment.payments SET status='REFUND_REQUESTED',refund_amount_minor=500 WHERE id=$1`, fundingPayment)
			checkFundingMutationBlocked("cash ledger drift", `UPDATE wallet.cash_accounts SET balance_minor=balance_minor+1 WHERE tenant_id=$1`, tenant)
			checkFundingMutationBlocked("cash revision drift", `UPDATE wallet.cash_accounts SET revision=revision+1 WHERE tenant_id=$1`, tenant)
		}
		checkStableProof()
	}
	if option.beforeApproval != nil {
		current = option.beforeApproval(t, ctx, root, f, current)
		fundingProof = `SELECT capture_sha256,funding_version FROM ordering.verify_carrier_shipment_funding($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`
		proofArgs = append(proofArgs[:4], append([]any{shipmentID}, proofArgs[4:]...)...)
		var retained string
		if err := fulfillmentOwner.QueryRow(ctx, fundingProof, proofArgs...).Scan(&retained, &proofVersion); err != nil || retained != originalProof || proofVersion != "retained-funding-v1" {
			t.Fatalf("rejected merchant changed retained original funding: %s %v", proofVersion, err)
		}
	}
	role := []string{adminpolicy.TenantAdmin}
	actor := func(managed bool) adminops.Principal {
		id := uuid.NewString()
		if managed {
			exec(`INSERT INTO configuration.admin_role_bindings(tenant_id,country,subject_id,roles,revision,updated_at)
				VALUES($1,$2,$3,$4,1,clock_timestamp())`, tenant, country, id, role)
		}
		return adminops.Principal{TenantID: tenant, Country: country, SubjectID: id, Roles: role,
			Capabilities: adminpolicy.DefaultAccess(role, managed).Capabilities, AuthMethods: []string{"webauthn"}, AuthenticatedAt: time.Now()}
	}
	maker, reviewer := actor(true), actor(true)
	policy, err := adminpolicy.NewService(admin, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	fallback, err := adminops.NewPostgresDomainExecutor(admin, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	adminClock := option.adminClock
	if adminClock == nil {
		adminClock = time.Now
	}
	operations, err := adminops.NewPostgresService(admin, adminClock, fallback)
	if err != nil {
		t.Fatal(err)
	}
	operations.SetAuthorizer(policy)
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	keyHash := sha256.Sum256(public)
	providerRecord := strings.Repeat("a", 64)
	const consignment = "verified-synthetic-product-shipment"
	command := adminops.Command{Domain: adminops.DomainOrder, Action: adminops.ActionApproveCarrierConsignment, TargetID: current.ID,
		Reason: "Review the exact synthetic carrier consignment for this paid order", CorrelationID: uuid.NewString(),
		Payload: map[string]any{"customer_id": f.scope.CustomerID, "vendor_id": vendor, "shipment_id": shipmentID, "ordering_revision": revision,
			"authority_id": generation.AuthorityID, "generation_id": generation.GenerationID, "consignment_reference": consignment,
			"provider_record_sha256": providerRecord, "verification_key_sha256": hex.EncodeToString(keyHash[:])}}
	if _, err := operations.Submit(maker, command); !errors.Is(err, adminops.ErrForbidden) {
		t.Fatalf("carrier operation was available before opt-in: %v", err)
	}
	if err := operations.EnableCarrierConsignmentApprovals(policy); err != nil || operations.CarrierConsignmentApprovalsReady(ctx) != nil {
		t.Fatalf("restricted Admin owner grant was unavailable: %v", err)
	}
	if _, err := operations.Submit(actor(false), command); !errors.Is(err, adminops.ErrForbidden) {
		t.Fatalf("unmanaged principal supplied carrier approval authority: %v", err)
	}
	change, err := operations.Submit(maker, command)
	if err != nil || change.Status != adminops.StatusPending || change.Risk != adminops.RiskHigh || len(change.ID) != 71 {
		t.Fatalf("independent carrier approval did not create a pending exact change: %v", err)
	}
	if option.adminClock != nil {
		var databaseTime bool
		if err := root.QueryRow(ctx, `SELECT created_at=updated_at
 AND created_at BETWEEN clock_timestamp()-interval '5 seconds' AND clock_timestamp()
 FROM admin.changes WHERE id=$1`, change.ID).Scan(&databaseTime); err != nil || !databaseTime {
			t.Fatal("application clock skew leaked into the governed proposal's database audit time", err)
		}
	}
	if _, err := operations.Approve(maker, change.ID, 1); !errors.Is(err, adminops.ErrFourEyesRequired) {
		t.Fatalf("maker could approve own carrier change: %v", err)
	}
	const issue = `SELECT ordering.issue_current_carrier_consignment($1,$2,$3,$4,$5,$6)`
	if _, err := admin.Exec(ctx, issue, tenant, country, current.ID, change.ID, maker.SubjectID, reviewer.SubjectID); err == nil {
		t.Fatal("a direct Admin SQL invocation consumed a pending change")
	}
	if _, err := transaction.Exec(ctx, issue, tenant, country, current.ID, change.ID, maker.SubjectID, reviewer.SubjectID); err == nil {
		t.Fatal("ordinary Transaction invoked the governed issuer")
	}
	checkPending := func() {
		t.Helper()
		var status string
		var reservations, approvals, audit int
		if err := root.QueryRow(ctx, `SELECT c.status,
			(SELECT count(*) FROM ordering.carrier_consignment_evidence_reservations WHERE order_id=$2),
			(SELECT count(*) FROM ordering.carrier_product_custody_authorizations WHERE order_id=$2),
			(SELECT count(*) FROM admin.operation_events WHERE correlation_id=$3 AND reason='FOUR_EYES_APPROVED')
			FROM admin.changes c WHERE c.id=$1`, change.ID, current.ID, command.CorrelationID).Scan(&status, &reservations, &approvals, &audit); err != nil ||
			status != "PENDING_APPROVAL" || reservations != 0 || approvals != 0 || audit != 0 {
			t.Fatalf("failed approval left partial state: %s %d %d %d %v", status, reservations, approvals, audit, err)
		}
	}
	if _, err := operations.Approve(reviewer, change.ID, 1); !errors.Is(err, adminops.ErrCarrierApprovalEvidence) {
		t.Fatalf("carrier approved without an independently verified consignment: %v", err)
	}
	checkPending()
	verifier, err := carrier.NewConsignmentObservationService(carrier.ConsignmentEvidenceConfig{Enabled: true,
		Authorities: []carrier.ConsignmentEvidenceAuthority{{ID: generation.AuthorityID, GenerationID: generation.GenerationID,
			TenantID: tenant, Country: country, VendorID: vendor, VerificationKey: public}}}, verifierPool, time.Now)
	if err != nil || verifier.Ready(ctx) != nil {
		t.Fatalf("isolated consignment verifier is unavailable: %v", err)
	}
	request := carrier.CustodyRequest{Scope: carrier.ShipmentScope{TenantID: tenant, Country: country, CustomerID: f.scope.CustomerID,
		VendorID: vendor, OrderID: current.ID, ShipmentID: shipmentID}, ExpectedRevision: revision, AuthorityID: generation.AuthorityID,
		GenerationID: generation.GenerationID, ConsignmentReference: consignment}
	now := time.Now().UTC().Truncate(time.Microsecond)
	body, err := json.Marshal(carrier.ConsignmentEvidencePayload{Kind: carrier.VerifiedProductConsignment, TenantID: tenant,
		Country: country, CustomerID: f.scope.CustomerID, VendorID: vendor, OrderID: current.ID, ShipmentID: shipmentID, OrderingRevision: revision,
		AuthorityID: generation.AuthorityID, GenerationID: generation.GenerationID, ConsignmentReference: consignment,
		EvidenceReference: "isolated-synthetic-proof", ProviderRecordSHA256: providerRecord, IssuedAt: now.Add(-time.Second).Format(time.RFC3339Nano),
		ExpiresAt: now.Add(2 * time.Minute).Format(time.RFC3339Nano)})
	if err != nil {
		t.Fatal(err)
	}
	signed := carrier.SignedConsignmentEvidence{AuthorityID: generation.AuthorityID, GenerationID: generation.GenerationID, Body: body,
		Signature: hex.EncodeToString(ed25519.Sign(private, carrier.ConsignmentEvidenceSigningBytes(generation.AuthorityID, generation.GenerationID, body)))}
	observation, err := verifier.Record(ctx, request, signed)
	if err != nil || observation.ID == "" || observation.Replayed {
		t.Fatalf("exact provider evidence did not create an observation: %v", err)
	}
	exec(`DELETE FROM identity.identity_roles WHERE identity_id=$1 AND role='VENDOR'`, vendor)
	if _, err := operations.Approve(reviewer, change.ID, 1); !errors.Is(err, adminops.ErrCarrierApprovalEvidence) {
		t.Fatalf("withdrawn vendor could still receive carrier approval: %v", err)
	}
	checkPending()
	exec(`INSERT INTO identity.identity_roles(identity_id,role,granted_at) VALUES($1,'VENDOR',clock_timestamp())`, vendor)
	refund, err := root.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer refund.Rollback(ctx)
	if _, err := refund.Exec(ctx, `UPDATE payment.payments SET refund_amount_minor=1 WHERE id=$1`, placed.Payment.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := operations.Approve(reviewer, change.ID, 1); !errors.Is(err, adminops.ErrRevisionConflict) {
		t.Fatalf("concurrent payment mutation did not defer approval: %v", err)
	}
	checkPending()
	if err := refund.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if applied, err := operations.Approve(reviewer, change.ID, 1); err != nil || applied.Status != adminops.StatusExecuted || applied.ApprovedBy != reviewer.SubjectID {
		t.Fatalf("current independent authority could not issue exact carrier consignment: %v", err)
	}
	if replay, err := operations.Approve(reviewer, change.ID, 1); err != nil || replay.Revision != 2 || replay.ID != change.ID {
		t.Fatalf("lost Admin approval acknowledgement did not replay: %v", err)
	}
	var approval, observed string
	var audits int
	if err := root.QueryRow(ctx, `SELECT g.approval_id::text,r.verified_observation_id::text,
		(SELECT count(*) FROM admin.operation_events WHERE correlation_id=$2 AND reason='FOUR_EYES_APPROVED')
		FROM ordering.carrier_consignment_governance_receipts g JOIN ordering.carrier_consignment_evidence_reservations r ON r.id=g.reservation_id
		WHERE g.change_id=$1`, change.ID, command.CorrelationID).Scan(&approval, &observed, &audits); err != nil || observed != observation.ID || audits != 1 {
		t.Fatalf("exact approval, observation, and audit did not commit together: %v", err)
	}
	binder, err := carrier.NewBinder(carrier.BinderConfig{Enabled: true, RequireCheckoutFunding: true, Generations: []carrier.ProviderGeneration{generation}}, transaction)
	if err != nil || binder.Ready(ctx) != nil {
		t.Fatalf("vendor binding authority unavailable: %v", err)
	}
	vendorService, err := vendorqueue.NewCarrierBindingService(transaction, binder)
	if err != nil || vendorService.Ready(ctx) != nil {
		t.Fatalf("vendor binding service unavailable: %v", err)
	}
	if err := vendorService.HandoffReady(ctx); err != nil {
		t.Fatal(err)
	}
	repo, err := vendorqueue.NewPostgresRepository(transaction)
	if err != nil {
		t.Fatal(err)
	}
	queue, err := vendorqueue.New(repo, f.orders, struct{ vendorqueue.FoodOrders }{}, struct{ vendorqueue.Bookings }{},
		func(ctx context.Context, scope order.Scope, key, id string, revision int64, reason string) (order.Order, bool, error) {
			return f.service.RejectVendorOrder(ctx, Scope{TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID}, key, id, revision, reason)
		})
	if err != nil {
		t.Fatal(err)
	}
	vendorHandler, err := vendorqueue.NewHandlerWithCarrier(queue, vendorService)
	if err != nil {
		t.Fatal(err)
	}
	idRepo, err := identity.NewPostgresRepository(integrationfixture.RuntimePool(t, ctx, root, "planext4u_identity_runtime"))
	if err != nil {
		t.Fatal(err)
	}
	currentSession, err := identity.NewSessionAuthority(idRepo, tenant, []string{country})
	if err != nil {
		t.Fatal(err)
	}
	jwtKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	const issuerName, audience, keyID = "https://synthetic-identity.example", "synthetic-vendor", "carrier-fixture-key"
	issuer, err := identity.NewJWTIssuer(identity.JWTIssuerConfig{Issuer: issuerName, Audience: audience, KeyID: keyID, Key: jwtKey, AccessTTL: 10 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	verifierJWT, err := gateway.NewJWTVerifier(gateway.JWTVerifierConfig{Issuer: issuerName, Audience: audience, Keys: map[string]*rsa.PublicKey{keyID: &jwtKey.PublicKey}})
	if err != nil {
		t.Fatal(err)
	}
	cfg := gateway.DefaultConfig(nil)
	cfg.RequireCurrentSession, cfg.SessionAuthority, cfg.UpstreamHandler = true, currentSession, vendorHandler
	signedGateway, err := gateway.NewHandler(cfg, verifierJWT, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	issueVendor := func(subject string) string {
		t.Helper()
		session := uuid.NewString()
		exec(`INSERT INTO identity.profiles(identity_id,updated_at) VALUES($1,clock_timestamp()) ON CONFLICT DO NOTHING`, subject)
		exec(`INSERT INTO identity.sessions(id,identity_id,tenant_id,country,device_id,device_reference,refresh_expires_at,authenticated_at,last_seen_at)
			VALUES($1,$2,$3,$4,'synthetic-vendor-device','synthetic-vendor-reference',clock_timestamp()+interval '1 hour',clock_timestamp(),clock_timestamp())`, session, subject, tenant, country)
		token, _, err := issuer.Issue(identity.Principal{Subject: subject, Session: session, TenantID: tenant, Country: country,
			Roles: []identity.Role{identity.RoleVendor}, AuthTime: time.Now()})
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	vendorToken := issueVendor(vendor)
	foreignVendor := uuid.NewString()
	exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'fixture',$1,clock_timestamp())`, foreignVendor, tenant)
	exec(`INSERT INTO identity.identity_roles(identity_id,role,granted_at) VALUES($1,'VENDOR',clock_timestamp())`, foreignVendor)
	exec(`INSERT INTO supply.vendor_applications(id,tenant_id,country,vendor_identity_id,revision,status,business_name,business_type,contact_name,verified,created_at,updated_at)
		VALUES(gen_random_uuid(),$1,$2,$3,1,'APPROVED','Other vendor','PRODUCT','Synthetic contact',true,clock_timestamp(),clock_timestamp())`, tenant, country, foreignVendor)
	foreignToken := issueVendor(foreignVendor)
	handoffPath := "/v1/vendor/queue/PRODUCT/" + current.ID + "/carrier"
	do := func(method, path, token string, revision int64, body map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		var raw []byte
		if method == http.MethodGet && path == handoffPath && shipmentID != "" {
			path += "?shipment_id=" + shipmentID
		}
		if body != nil && shipmentID != "" && body["shipment_id"] == "" {
			copy := make(map[string]string, len(body)+1)
			for k, v := range body {
				copy[k] = v
			}
			copy["shipment_id"] = shipmentID
			body = copy
		}
		if body != nil {
			raw, _ = json.Marshal(body)
		}
		r := httptest.NewRequest(method, path, bytes.NewReader(raw))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("X-Planext4u-Subject", vendor) // Gateway must replace spoofed scope.
		r.Header.Set("If-Match", fmt.Sprintf(`"%d"`, revision))
		if body != nil {
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Idempotency-Key", "synthetic-carrier-handoff-attempt")
		}
		w := httptest.NewRecorder()
		signedGateway.ServeHTTP(w, r)
		return w
	}
	checkStatus := func(w *httptest.ResponseRecorder, status int) {
		t.Helper()
		if w.Code != status {
			t.Fatalf("HTTP status %d, wanted %d: %s", w.Code, status, w.Body.String())
		}
	}
	listed := do(http.MethodGet, "/v1/vendor/queue", vendorToken, revision, nil)
	checkStatus(listed, http.StatusOK)
	var queuePage vendorqueue.Page
	if err := json.Unmarshal(listed.Body.Bytes(), &queuePage); err != nil || len(queuePage.Items) != 1 || !queuePage.Items[0].CarrierShipping {
		t.Fatalf("exact ready product did not offer carrier discovery: %v", err)
	}
	checkStatus(do(http.MethodGet, handoffPath, foreignToken, revision, nil), http.StatusNotFound)
	checkStatus(do(http.MethodGet, handoffPath, vendorToken, revision+1, nil), http.StatusNotFound)
	checkStatus(do(http.MethodGet, handoffPath+"?shipment_id="+uuid.NewString(), vendorToken, revision, nil), http.StatusNotFound)
	checkStatus(do(http.MethodPost, handoffPath, foreignToken, revision, map[string]string{"approval_id": approval}), http.StatusNotFound)
	exec(`DELETE FROM identity.identity_roles WHERE identity_id=$1 AND role='VENDOR'`, vendor)
	checkStatus(do(http.MethodGet, handoffPath, vendorToken, revision, nil), http.StatusUnauthorized)
	exec(`INSERT INTO identity.identity_roles(identity_id,role,granted_at) VALUES($1,'VENDOR',clock_timestamp())`, vendor)
	discovered := do(http.MethodGet, handoffPath, vendorToken, revision, nil)
	checkStatus(discovered, http.StatusOK)
	var unbound vendorqueue.CarrierHandoff
	if err := json.Unmarshal(discovered.Body.Bytes(), &unbound); err != nil || unbound.ApprovalID != approval || unbound.BindingID != "" ||
		strings.Contains(discovered.Body.String(), consignment) || strings.Contains(discovered.Body.String(), f.scope.CustomerID) {
		t.Fatalf("vendor did not receive the scoped opaque approval: %v", err)
	}
	input := map[string]string{"approval_id": approval}
	if option.rollbackRace {
		testCarrierFundingDownWaitsForBinding(t, ctx, root, vendorService,
			vendorqueue.Scope{TenantID: tenant, Country: country, VendorID: vendor},
			vendorqueue.CarrierBindingRequest{OrderID: current.ID, ShipmentID: shipmentID, ApprovalID: approval, ExpectedRevision: revision})
	}
	testCarrierMobileHandoff(t, ctx, root, signedGateway, vendorToken, current.ID, approval, 1)

	// The first response is discarded. A fresh read and replay must recover one committed binding.
	checkStatus(do(http.MethodPost, handoffPath, vendorToken, revision, input), http.StatusOK)
	recovered := do(http.MethodGet, handoffPath, vendorToken, revision, nil)
	checkStatus(recovered, http.StatusOK)
	var saved vendorqueue.CarrierHandoff
	if err := json.Unmarshal(recovered.Body.Bytes(), &saved); err != nil || saved.BindingID == "" || saved.ApprovalID != approval || saved.BoundAt == nil {
		t.Fatalf("lost vendor response was not recoverable by signed read: %v", err)
	}
	replayed := do(http.MethodPost, handoffPath, vendorToken, revision, input)
	checkStatus(replayed, http.StatusOK)
	var bound carrier.Status
	if err := json.Unmarshal(replayed.Body.Bytes(), &bound); err != nil || !bound.Replayed || bound.BindingID != saved.BindingID ||
		replayed.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatalf("vendor replay changed the exact binding: %v", err)
	}
	var savedProof, savedVersion string
	if err := root.QueryRow(ctx, `SELECT capture_sha256,funding_version FROM fulfillment.carrier_product_binding_authorizations WHERE binding_id=$1`, bound.BindingID).
		Scan(&savedProof, &savedVersion); err != nil || savedProof != originalProof || savedVersion != proofVersion {
		t.Fatalf("binding did not preserve original funding: %v", err)
	}
	if points > 0 || cashMinor > 0 {
		for _, owner := range []string{"commerce", "payment", "ordering", "fulfillment", "wallet"} {
			migration := map[string]string{"commerce": "000027_carrier_checkout_funding", "payment": "000022_carrier_checkout_tender",
				"ordering": "000029_carrier_checkout_funding", "fulfillment": "000040_carrier_checkout_funding", "wallet": "000016_carrier_catalog_cash_debit"}[owner]
			raw, err := os.ReadFile(filepath.Join("../../migrations", owner, migration+".down.sql"))
			if err != nil {
				t.Fatal(err)
			}
			tx, err := root.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			_, failure := tx.Exec(ctx, string(raw))
			tx.Rollback(ctx)
			if failure == nil || !strings.Contains(failure.Error(), "roll-forward repair") {
				t.Fatalf("%s rollback discarded original tender authority: %v", owner, failure)
			}
		}
	}
	if points == 0 && cashMinor == 0 && option.beforeApproval == nil && option.afterDelivery == nil {
		carrierFundingMigrationRoundtrip(t, ctx, root)
	}
	if points > 0 {
		if _, _, err := f.points.Redeem(walletScope(f.scope), key(), "later-carrier-points-"+uuid.NewString(), 100); err != nil {
			t.Fatal(err)
		}
	}
	if cash != nil {
		if _, _, err := cash.Reserve(ctx, cashScope(f.scope), key(), walletcash.Source{Kind: "CATALOG", ID: "later-hold-" + uuid.NewString()},
			payment.Money{AmountMinor: 100, Currency: "INR"}); err != nil {
			t.Fatal(err)
		}
	}
	checkStableProof()
	callbackPool := integrationfixture.RuntimePool(t, ctx, root, carrier.CallbackRole)
	callbackKey := []byte("separate-synthetic-key-for-governed-carrier-callback")
	callbackAuthority := carrier.Authority{ID: generation.AuthorityID, GenerationID: generation.GenerationID,
		TenantID: tenant, Country: country, SigningKey: callbackKey}
	listener, err := carrier.NewDeliveryAttester(carrier.Config{Enabled: true, Authorities: []carrier.Authority{callbackAuthority}}, callbackPool, time.Now)
	if err != nil || listener.IngressReady(ctx) != nil {
		t.Fatalf("isolated delivery listener was unavailable: %v", err)
	}
	for index, stage := range []string{carrier.StageCustodyAccepted, carrier.StageInTransit, carrier.StageDelivered} {
		var stamp time.Time
		if err := root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&stamp); err != nil {
			t.Fatal(err)
		}
		issued := stamp.UTC().Format(time.RFC3339Nano)
		event := carrier.Event{BindingID: bound.BindingID, ConsignmentReference: consignment, EventID: "governed-" + uuid.NewString(),
			Sequence: int64(index + 1), Stage: stage, OccurredAt: issued}
		if stage == carrier.StageDelivered {
			event.ProofReference, event.ProofSHA256 = "synthetic-delivery-proof", strings.Repeat("b", 64)
		}
		body, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		signed := carrier.SignedCallback{AuthorityID: generation.AuthorityID, GenerationID: generation.GenerationID,
			IssuedAt: issued, Signature: carrier.SignCallback(callbackKey, generation.AuthorityID, generation.GenerationID, issued, body), Body: body}
		if _, err := listener.RecordCallback(ctx, signed); err != nil {
			t.Fatalf("verified carrier stage %s: %v", stage, err)
		}
	}
	freshOrders, err := order.NewPostgresService(transaction, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	ack, err := order.NewPostgresCarrierDeliveryAcknowledger(freshOrders, binder)
	if err != nil {
		t.Fatal(err)
	}
	if cash != nil {
		exec(`UPDATE wallet.cash_topup_intents SET state='REQUIRES_REVIEW' WHERE payment_id=$1`, fundingPayment)
		blocked, err := ack.RecoverPage(ctx, order.CarrierRecoveryScope{TenantID: tenant, Country: country,
			AuthorityID: generation.AuthorityID, GenerationID: generation.GenerationID}, "", 10)
		if err != nil || blocked.Acknowledged != 0 || blocked.Deferred != 1 {
			t.Fatalf("current wallet hold did not defer delivery: %+v %v", blocked, err)
		}
		verified, err := f.payments.Get(paymentScope(f.scope), fundingPayment)
		if err != nil {
			t.Fatal(err)
		}
		if err := cash.ApplyProviderOutcome(ctx, verified); err != nil {
			t.Fatalf("verified original funding could not recover hold: %v", err)
		}
		checkStableProof()
	}
	page, err := ack.RecoverPage(ctx, order.CarrierRecoveryScope{TenantID: tenant, Country: country,
		AuthorityID: generation.AuthorityID, GenerationID: generation.GenerationID}, "", 10)
	if err != nil || page.Acknowledged != 1 {
		t.Fatalf("fresh worker did not recover governed delivery: %+v %v", page, err)
	}
	delivered, err := freshOrders.Get(buyer, current.ID)
	if err != nil {
		t.Fatal(err)
	}
	if multi {
		part, found := order.FindVendorShipment(delivered, vendor)
		expectedOrder := order.StatusPlaced
		if option.beforeApproval != nil {
			expectedOrder = order.StatusDeliveredPendingConfirmation
		}
		if !found || delivered.Status != expectedOrder || part.Status != order.StatusDeliveredPendingConfirmation || part.Timeline[len(part.Timeline)-1].Actor != "CARRIER" {
			t.Fatal("exact merchant shipment did not show governed delivery")
		}
		for _, sibling := range delivered.Shipments {
			expectedSibling := order.StatusPlaced
			if option.beforeApproval != nil {
				expectedSibling = order.StatusRejected
			}
			if sibling.ID != shipmentID && sibling.Status != expectedSibling {
				t.Fatal("carrier changed unrelated merchant custody")
			}
		}
	} else if delivered.Status != order.StatusDeliveredPendingConfirmation || delivered.Timeline[len(delivered.Timeline)-1].Actor != "CARRIER" {
		t.Fatal("exact Customer order did not show governed delivery")
	}
	var notifications, riderTasks int
	if err := root.QueryRow(ctx, `SELECT (SELECT count(*) FROM ordering.notification_intents WHERE order_id=$1 AND order_revision=$2),
		(SELECT count(*) FROM fulfillment.delivery_tasks WHERE order_id=$1)`, current.ID, delivered.Revision).Scan(&notifications, &riderTasks); err != nil || notifications != 1 || riderTasks != 0 {
		t.Fatalf("delivery side effects notifications=%d riderTasks=%d err=%v", notifications, riderTasks, err)
	}
	if option.afterDelivery != nil {
		option.afterDelivery(t, carrierCheckoutTestContext{ctx: ctx, root: root, transaction: transaction, owner: fulfillmentOwner,
			f: f, delivered: delivered, payment: placed.Payment, originalProof: originalProof, generation: generation, binder: binder,
			bindings: vendorService, operations: operations, maker: maker, reviewer: reviewer, listener: listener, callbackKey: callbackKey,
			handoff: func(part order.Shipment, approval string) carrier.Status {
				token := issueVendor(part.VendorID)
				testCarrierMobileHandoff(t, ctx, root, signedGateway, token, current.ID, approval, 2)
				path := handoffPath + "?shipment_id=" + part.ID
				checkStatus(do(http.MethodGet, path, token, part.Revision, nil), http.StatusOK)
				response := do(http.MethodPost, handoffPath, token, part.Revision, map[string]string{"approval_id": approval, "shipment_id": part.ID})
				checkStatus(response, http.StatusOK)
				var bound carrier.Status
				if err := json.Unmarshal(response.Body.Bytes(), &bound); err != nil || bound.BindingID == "" {
					t.Fatal("missing signed binding", err)
				}
				checkStatus(do(http.MethodGet, path, token, part.Revision, nil), http.StatusOK)
				return bound
			}})
	}
	t.Log("signed Vendor route recovered one exact funded binding after the response was lost; a fresh worker recovered one delivery and notification")
}

func testCarrierMobileHandoff(t *testing.T, ctx context.Context, root *pgxpool.Pool, handler http.Handler, token, orderID, approval string, expectedBindings int) {
	t.Helper()
	handoffPath := "/v1/vendor/queue/PRODUCT/" + orderID + "/carrier"
	if runner := os.Getenv("P4U_VENDOR_CARRIER_MOBILE_RUNNER"); runner != "" {
		info, err := os.Stat(runner)
		if err != nil || !filepath.IsAbs(runner) || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
			t.Fatal("the mobile runner must be an absolute executable fixture")
		}
		var dropped atomic.Bool
		var posts atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reply := httptest.NewRecorder()
			handler.ServeHTTP(reply, r)
			if r.Method == http.MethodPost && r.URL.Path == handoffPath {
				posts.Add(1)
				if reply.Code == http.StatusOK && dropped.CompareAndSwap(false, true) {
					// The owner committed, but the client receives an uncertain
					// gateway failure instead of its successful acknowledgement.
					w.Header().Set("Content-Type", "application/problem+json")
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = io.WriteString(w, `{"type":"about:blank","title":"Temporary fixture outage","status":503}`)
					return
				}
			}
			for key, values := range reply.Header() {
				for _, value := range values {
					w.Header().Add(key, value)
				}
			}
			w.WriteHeader(reply.Code)
			_, _ = w.Write(reply.Body.Bytes())
		}))
		defer server.Close()
		directory := t.TempDir()
		if err := os.Chmod(directory, 0o700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(directory, "carrier-mobile.json")
		payload, err := json.Marshal(map[string]any{"url": server.URL, "token": token, "order_id": orderID, "approval_id": approval})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, payload, 0o600); err != nil {
			t.Fatal(err)
		}
		command := osexec.CommandContext(ctx, runner)
		command.Env = append(os.Environ(), "P4U_VENDOR_CARRIER_MOBILE_FIXTURE="+path)
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("signed Flutter carrier journey: %v\n%s", err, output)
		}
		var bindings int
		if err := root.QueryRow(ctx, `SELECT count(*) FROM fulfillment.carrier_product_bindings WHERE order_id=$1`, orderID).Scan(&bindings); err != nil ||
			bindings != expectedBindings || !dropped.Load() || posts.Load() != 1 {
			t.Fatalf("mobile recovery duplicated or missed a handoff: bindings=%d POSTs=%d dropped=%t error=%v", bindings, posts.Load(), dropped.Load(), err)
		}
		t.Log("signed Flutter client recovered one committed handoff after a substituted 503; a fresh controller read the same binding without another POST")
	}
}
