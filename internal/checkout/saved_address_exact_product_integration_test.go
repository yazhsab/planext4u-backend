//go:build integration

package checkout

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/deliverysync"
	"github.com/yazhsab/planext4u-backend/internal/food"
	"github.com/yazhsab/planext4u-backend/internal/fulfillment"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/walletcash"
)

type productErasureMediaFixture struct{ tenant, rider, task, photo string }

func (f productErasureMediaFixture) Validate(_ context.Context, tenant, country, rider, photo string, purpose media.Purpose, resources ...string) error {
	if tenant != f.tenant || country != "IN" || rider != f.rider || photo != f.photo || purpose != media.PurposeDeliveryPhoto || len(resources) != 1 || resources[0] != f.task {
		return errors.New("unexpected synthetic photo authority")
	}
	return nil
}

func TestPostgresSavedAddressProductErasureRequiresExactLiveHistoryAndRestore(t *testing.T) {
	testSavedAddressProductErasure(t, "SAVED_ADDRESS_EXACT_PRODUCT_ERASURE_DATABASE_TEST_URL", 0, 0)
}

func TestPostgresSavedAddressPointsProductErasureRequiresExactConsentAndRestore(t *testing.T) {
	testSavedAddressProductErasure(t, "SAVED_ADDRESS_POINTS_PRODUCT_ERASURE_DATABASE_TEST_URL", 400, 0)
}

func TestPostgresSavedAddressCashProductErasureRequiresExactFundingAndRestore(t *testing.T) {
	const dsnVar = "SAVED_ADDRESS_CASH_PRODUCT_ERASURE_DATABASE_TEST_URL"
	for _, variant := range []struct {
		name         string
		points, cash int64
	}{{"cash-only", 0, 20000}, {"cash-and-hosted", 0, 8000}, {"points-cash-and-hosted", 400, 8000}} {
		t.Run(variant.name, func(t *testing.T) {
			testSavedAddressProductErasure(t, dsnVar, variant.points, variant.cash)
		})
	}
}

const savedAddressZeroProductDSN = "SAVED_ADDRESS_ZERO_PRODUCT_ERASURE_DATABASE_TEST_URL"

func TestPostgresSavedAddressZeroProductErasureRequiresExactPointConsentAndRestore(t *testing.T) {
	t.Run("points-only", func(t *testing.T) {
		testSavedAddressProductErasure(t, savedAddressZeroProductDSN, 20000, 0)
	})
	t.Run("points-and-cash", func(t *testing.T) {
		testSavedAddressProductErasure(t, savedAddressZeroProductDSN, 400, 19600)
	})
}

func testSavedAddressProductErasure(t *testing.T, dsnVar string, points, cashMinor int64) {
	t.Helper()
	if dsn := os.Getenv(dsnVar); dsn != "" {
		target, err := url.Parse(dsn)
		if err != nil || (target.Hostname() != "127.0.0.1" && target.Hostname() != "localhost") ||
			!strings.HasPrefix(target.Path, "/p4u_authority_") {
			t.Fatal("product erasure requires a disposable local authority database")
		}
	}
	ctx, root := integrationfixture.Database(t, dsnVar)
	transaction := integrationfixture.RuntimePool(t, ctx, root, "planext4u_transaction_runtime")
	admin := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_runtime")
	commerceOwner := integrationfixture.RuntimePool(t, ctx, root, "planext4u_commerce_owner")
	fulfillmentRuntime := integrationfixture.RuntimePool(t, ctx, root, "planext4u_fulfillment_runtime")
	var clock time.Time
	if err := root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&clock); err != nil {
		t.Fatal(err)
	}
	old := clock.UTC().Add(-7 * 24 * time.Hour)
	start, quoteTTL, retention := old, 10*time.Minute, 2
	if points > 0 || cashMinor > 0 {
		// The real Wallet writer enforces the first debit against database time.
		// Let the original authorized quote expire after the synthetic journey.
		start, quoteTTL, retention = clock.UTC().Truncate(time.Second).Add(123450*time.Microsecond), 6*time.Second, 0
	}
	f := newPGPlaceFixtureAt(t, root, transaction, start, points, quoteTTL)
	f.service.deps.RequirePointConsent = points > 0
	var fundingPaymentID string
	method, initialStatus := payment.MethodRazorpay, order.StatusPendingPayment
	if cashMinor > 0 {
		cash := integrationfixture.CashWallet(t, ctx, root, f.payments, f.clock)
		f.service.deps.CashWallet = cash
		f.service.deps.Payers = refillReviewPayer(func(context.Context, Scope) (payment.Payer, error) {
			return payment.Payer{Name: "Synthetic product customer", Email: "synthetic-product@example.test"}, nil
		})
		topup, _, err := cash.CreateTopup(ctx, cashScope(f.scope), "product-erasure-funding-"+uuid.NewString(),
			walletcash.TopupRequest{AmountMinor: 30000, Currency: "INR", PaymentMethod: payment.MethodRazorpay})
		if err != nil || topup.Payment == nil {
			t.Fatalf("initialize actual Cash Wallet funding: %v", err)
		}
		fundingPaymentID = topup.Payment.ID
		f.capture(t, *topup.Payment)
		if count, err := f.payments.ProcessOutcomes(ctx, 1, func(ctx context.Context, _ string, paid payment.Payment) error {
			return cash.ApplyProviderOutcome(ctx, paid)
		}); err != nil || count != 1 {
			t.Fatalf("acknowledge actual Cash Wallet funding: count=%d err=%v", count, err)
		}
		f.quote, _, err = f.service.Quote(ctx, f.scope, "cash-erasure-quote-"+uuid.NewString(), QuoteRequest{
			CartRevision: f.quote.CartRevision, AddressID: f.quote.Address.ID, DeliverySlot: f.quote.Delivery.ID,
			WalletPoints: points, CashWalletMinor: cashMinor})
		if err != nil {
			t.Fatal(err)
		}
	}
	if f.quote.Total.AmountMinor == 0 {
		method, initialStatus = payment.MethodWallet, order.StatusPlaced
	}
	zeroPoints := method == payment.MethodWallet && points > 0
	if dsnVar == savedAddressZeroProductDSN &&
		(!zeroPoints || !slices.Equal(f.quote.PaymentMethods, []payment.Method{payment.MethodWallet})) {
		t.Fatalf("expected a zero-remainder WALLET-only quote: remainder=%d methods=%v", f.quote.Total.AmountMinor, f.quote.PaymentMethods)
	}
	tenant, subject, address := f.scope.TenantID, f.scope.CustomerID, f.quote.Address.ID
	evidence, requester, approver := uuid.NewString(), uuid.NewString(), uuid.NewString()
	catalog := strings.Repeat("a", 64)
	change := "change-" + strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "")
	correlation := uuid.NewString()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := root.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at)
		VALUES($1,$2,'synthetic',$1,$3)`, subject, tenant, old)
	exec(`INSERT INTO identity.account_deletion_requests(id,identity_id,status,requested_at,effective_at)
		VALUES(gen_random_uuid(),$1,'SCHEDULED',$2,$3)`, subject, old, time.Now().UTC().Add(-time.Hour))
	const registerPolicy = `INSERT INTO configuration.erasure_registry_versions
		(tenant_id,jurisdiction,kind,entity_id,revision,active,subject_id,field_id,evidence_id,terms,change_id,
		 fingerprint,action,issuing_country,requested_by,approved_by,created_at)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,gen_random_uuid(),$11,$12,'IN',$13,$14,clock_timestamp())`
	const headPolicy = `INSERT INTO configuration.erasure_registry_heads(tenant_id,jurisdiction,kind,entity_id,revision)
		VALUES($1,$2,$3,$4,$5) ON CONFLICT(tenant_id,jurisdiction,kind,entity_id) DO UPDATE SET revision=EXCLUDED.revision`
	exec(registerPolicy, tenant, "IN", "EVIDENCE", evidence, 1, true, "", "", "", `{}`, catalog, "REGISTER_ERASURE_EVIDENCE", requester, approver)
	exec(headPolicy, tenant, "IN", "EVIDENCE", evidence, 1)
	policy := fmt.Sprintf(`{"catalog_fingerprint":"%s","rules":[{"field_id":"transaction.saved_addresses","trigger":"EFFECTIVE_ACCOUNT_DELETION","decision":"ERASE","retention_days":%d}]}`, catalog, retention)
	exec(registerPolicy, tenant, "IN", "POLICY", "account-erasure", 1, true, "", "", evidence, policy, catalog, "PUBLISH_ERASURE_POLICY", requester, approver)
	exec(headPolicy, tenant, "IN", "POLICY", "account-erasure", 1)
	exec(`INSERT INTO admin.changes(id,revision,tenant_id,country,command,risk,status,requested_by,approved_by,created_at,updated_at)
		VALUES($1,2,$2,'IN',jsonb_build_object('domain','POLICY','action','ERASE_SAVED_ADDRESSES','target_id',$3::text,'correlation_id',$4::text,
		'payload',jsonb_build_object('jurisdiction','IN','expected_revision',1,'evidence_id',$5::text)),'HIGH','EXECUTED',$6,$7,now(),now())`,
		change, tenant, subject, correlation, evidence, requester, approver)
	exec(`INSERT INTO admin.operation_events(tenant_id,country,actor_id,action,target_id,outcome,reason,correlation_id,created_at)
		VALUES($1,'IN',$2,'POLICY.ERASE_SAVED_ADDRESSES',$3,'SUCCEEDED','FOUR_EYES_APPROVED',$4,clock_timestamp())`, tenant, approver, subject, correlation)
	const erase = `SELECT commerce.execute_saved_address_erasure($1,'IN',$2,$3,1,$4,$5)`
	checkErasure := func(want string) {
		t.Helper()
		var got string
		if err := admin.QueryRow(ctx, erase, tenant, subject, change, evidence, catalog).Scan(&got); err != nil || got != want {
			t.Fatalf("product erasure=%q want %q: %v", got, want, err)
		}
	}
	setHold := func(jurisdiction, field, id string, active bool) {
		t.Helper()
		revision, action := 1, "PLACE_ERASURE_HOLD"
		if !active {
			revision, action = 2, "RELEASE_ERASURE_HOLD"
		}
		exec(registerPolicy, tenant, jurisdiction, "HOLD", id, revision, active, subject, field, evidence, `{}`, catalog, action, requester, approver)
		exec(headPolicy, tenant, jurisdiction, "HOLD", id, revision)
	}

	placed, _, err := f.service.Place(ctx, f.scope, f.key, f.quote.ID, method)
	if err != nil || placed.Order.Status != initialStatus {
		t.Fatalf("normal placement: status=%s err=%v", placed.Order.Status, err)
	}
	if points > 0 && (placed.WalletDebit == nil || placed.WalletDebit.DeltaPoints != -points ||
		placed.Payment.Amount.AmountMinor != f.quote.Total.AmountMinor || placed.Payment.Method != method) {
		t.Fatal("actual checkout did not conserve reviewed points and the exact payment marker or remainder")
	}
	if cashMinor > 0 && (placed.CashWalletDebit == nil || placed.CashWalletDebit.DeltaMinor != -cashMinor ||
		placed.Order.Snapshot.CashTender == nil || placed.Order.Snapshot.CashTender.DebitID != placed.CashWalletDebit.ID ||
		placed.Payment.Method != method || placed.Payment.Amount.AmountMinor != f.quote.Total.AmountMinor) {
		t.Fatal("actual cash checkout did not preserve its exact debit and payment marker or remainder")
	}
	checkErasure("BLOCKED")
	f.advance(time.Second)
	if method != payment.MethodWallet {
		f.capture(t, placed.Payment)
		if count, err := f.payments.ProcessOutcomes(ctx, 1, f.service.ApplyProviderOutcome); err != nil || count != 1 {
			t.Fatalf("normal checkout payment acknowledgement: count=%d err=%v", count, err)
		}
	}
	if count, err := f.service.RecoverPayments(ctx, 1); err != nil || count != 1 {
		t.Fatalf("checkout recovery completion: count=%d err=%v", count, err)
	}
	current, err := f.orders.Get(orderScope(f.scope), placed.Order.ID)
	if err != nil || current.Status != order.StatusPlaced || len(current.Shipments) != 0 {
		t.Fatalf("single vendor order is not placed: status=%s err=%v", current.Status, err)
	}
	for _, status := range []order.Status{order.StatusAccepted, order.StatusPacking, order.StatusReadyForHandover} {
		f.advance(time.Second)
		current, _, err = f.orders.Transition(orderScope(f.scope), "synthetic-product-order-"+string(status), current.ID, current.Revision, status, "VENDOR", "Synthetic fulfillment")
		if err != nil {
			t.Fatal(err)
		}
	}
	rider, task, photo := uuid.NewString(), uuid.NewString(), uuid.NewString()
	exec(`INSERT INTO fulfillment.policies(tenant_id,country,version,offer_ttl_seconds,location_ttl_seconds,
		chat_after_delivery_seconds,settlement_cooling_seconds,commission_basis_points,tax_basis_points,updated_at)
		VALUES($1,'IN','synthetic-product-proof',60,60,60,0,0,0,$2)`, tenant, old)
	exec(`INSERT INTO fulfillment.rider_profiles(id,tenant_id,country,rider_identity_id,revision,status,full_name,phone_masked,vehicle_type,vehicle_number,
		bank_reference,bank_status,zones,max_concurrent,documents,created_at,updated_at)
		VALUES(gen_random_uuid(),$1,'IN',$2,1,'APPROVED','Synthetic rider','****0001','BIKE','SYNTHETIC',
		'synthetic-bank','VERIFIED',ARRAY['600001'],2,'[]',$3,$3)`, tenant, rider, old)
	riders, err := fulfillment.NewPostgresService(fulfillmentRuntime, f.clock)
	if err != nil {
		t.Fatal(err)
	}
	meals, err := food.NewPostgresService(transaction, f.payments, f.points, f.clock)
	if err != nil {
		t.Fatal(err)
	}
	bridge, err := deliverysync.New(f.orders, meals, func(context.Context, string, string, string) (string, error) { return "", food.ErrNotFound })
	if err != nil {
		t.Fatal(err)
	}
	bridge.SetCODAuthority(f.payments)
	riders.SetDispatchAuthority(bridge)
	riders.SetMediaValidator(productErasureMediaFixture{tenant, rider, task, photo})
	riderActor := fulfillment.Actor{TenantID: tenant, Country: "IN", Subject: rider, Roles: []string{"RIDER"}}
	dispatch := fulfillment.Actor{TenantID: tenant, Country: "IN", Subject: uuid.NewString(), Roles: []string{"DISPATCH"}, MFAVerified: true}
	if _, _, err := riders.StartDuty(riderActor, "synthetic-product-erasure-duty", "600001"); err != nil {
		t.Fatal(err)
	}
	seed := fulfillment.TaskSeed{ID: task, OrderID: current.ID, OrderType: "PRODUCT", RegionID: "CHENNAI", TerritoryID: uuid.NewString(),
		ZoneID: "600001", DistanceMeters: 500, Earning: fulfillment.Money{AmountMinor: 3000, Currency: "INR"}, DeliveryOTP: "123456",
		CustomerID: subject, CounterpartyID: current.Snapshot.Lines[0].VendorID,
		Pickup:  fulfillment.Stop{Label: "Synthetic pickup", AddressToken: "pickup_token", Point: fulfillment.Point{Latitude: 13.0827, Longitude: 80.2707}},
		Dropoff: fulfillment.Stop{Label: "Synthetic dropoff", AddressToken: "dropoff_token", Point: fulfillment.Point{Latitude: 13.083, Longitude: 80.271}}}
	value, err := riders.SeedTask(dispatch, seed)
	if err != nil {
		t.Fatal(err)
	}
	value, _, err = riders.OfferTask(dispatch, "synthetic-product-erasure-offer", task, value.Revision)
	if err != nil {
		t.Fatal(err)
	}
	f.advance(time.Second)
	value, _, err = riders.AcceptOffer(riderActor, "synthetic-product-erasure-accept", task, value.Revision)
	if err != nil {
		t.Fatal(err)
	}
	f.advance(time.Second)
	value, _, err = riders.MarkPickedUp(riderActor, "synthetic-product-erasure-pickup", task, value.Revision)
	if err != nil {
		t.Fatal(err)
	}
	f.advance(time.Second)
	integrationfixture.ReadyDeliveryPhoto(t, ctx, root, tenant, "IN", rider, task, photo, f.clock())
	if _, _, err = riders.CompleteDelivery(riderActor, "synthetic-product-erasure-complete", task, value.Revision,
		fulfillment.CompletionRequest{OTP: seed.DeliveryOTP, BlurredPhotoAssetID: photo}); err != nil {
		t.Fatal(err)
	}
	checkErasure("BLOCKED")
	f.advance(time.Second)
	if count, err := riders.ProcessDeliveryEvents(ctx, bridge, 10); err != nil || count != 3 {
		t.Fatalf("real Order delivery bridge: count=%d err=%v", count, err)
	}
	current, err = f.orders.Get(orderScope(f.scope), current.ID)
	if err != nil || current.Status != order.StatusDeliveredPendingConfirmation {
		t.Fatalf("actual delivery was not consumed: status=%s err=%v", current.Status, err)
	}
	f.advance(time.Second)
	current, _, err = f.orders.Transition(orderScope(f.scope), "synthetic-product-customer-confirm", current.ID, current.Revision, order.StatusCompleted, "CUSTOMER", "Synthetic confirmation")
	if err != nil {
		t.Fatal(err)
	}
	if points > 0 || cashMinor > 0 {
		for {
			var mature bool
			if err := root.QueryRow(ctx, `SELECT clock_timestamp()>=greatest($1::timestamptz,$2::timestamptz)`, f.quote.ExpiresAt, f.clock().Add(time.Second)).Scan(&mature); err != nil {
				t.Fatal(err)
			}
			if mature {
				break
			}
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
	if points > 0 {
		intent, found, err := f.store.loadPlaceIntent(ctx, f.scope, f.key, f.quote.ID+"\x00"+string(method))
		if err != nil || !found || intent.PointAuthorizationVersion != pointPurchaseDeadlineVersion {
			t.Fatalf("exact persisted points intent unavailable: %v", err)
		}
		const pointsProof = `SELECT wallet.saved_address_checkout_points_debit_fingerprint($1,'IN',$2,$3,$4,$5,$6,$7,clock_timestamp())`
		var exact, foreign *string
		if err = commerceOwner.QueryRow(ctx, pointsProof, tenant, subject, intent.ID, f.key, placed.WalletDebit.ID, points, f.quote.ExpiresAt).Scan(&exact); err != nil || exact == nil || len(*exact) != 64 {
			t.Fatalf("Wallet owner proof unavailable: %v", err)
		}
		if err = commerceOwner.QueryRow(ctx, pointsProof, tenant, subject, intent.ID, f.key+"-other", placed.WalletDebit.ID, points, f.quote.ExpiresAt).Scan(&foreign); err != nil || foreign != nil {
			t.Fatalf("wrong purchase command supplied a Wallet proof: %v", err)
		}
		if _, err = transaction.Exec(ctx, pointsProof, tenant, subject, intent.ID, f.key, placed.WalletDebit.ID, points, f.quote.ExpiresAt); err == nil {
			t.Fatal("transaction runtime gained scoped Wallet erasure authority")
		}
		tx, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if _, err = tx.Exec(ctx, `DELETE FROM wallet.point_purchase_authorizations WHERE debit_entry_id=$1`, placed.WalletDebit.ID); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(ctx, `SET LOCAL ROLE planext4u_admin_runtime`); err != nil {
			t.Fatal(err)
		}
		var outcome string
		if err = tx.QueryRow(ctx, erase, tenant, subject, change, evidence, catalog).Scan(&outcome); err != nil || outcome != "BLOCKED" {
			t.Fatalf("missing purchase consent was accepted: %s, %v", outcome, err)
		}
		if err = tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
	}
	var priorFingerprint *string
	if err := commerceOwner.QueryRow(ctx, `SELECT commerce.saved_address_exact_product_fingerprint_v1($1,'IN',$2,
		clock_timestamp()-make_interval(days=>$3))`, tenant, subject, retention).Scan(&priorFingerprint); err != nil {
		t.Fatal(err)
	}
	if cashMinor > 0 {
		var purchasedAllowed, unusedAllowed bool
		if err := commerceOwner.QueryRow(ctx, `WITH copied AS (SELECT snapshot,gen_random_uuid() AS other_id FROM commerce.checkout_quotes WHERE id=$1)
			SELECT commerce.saved_address_quote_can_redact(snapshot,$1,clock_timestamp()),
			commerce.saved_address_quote_can_redact(jsonb_set(snapshot,'{id}',to_jsonb(other_id)),other_id,clock_timestamp())
			FROM copied`, f.quote.ID).Scan(&purchasedAllowed, &unusedAllowed); err != nil || !purchasedAllowed || unusedAllowed {
			t.Fatalf("retained purchase and unused cash quote were not distinguished: %v", err)
		}
		tx, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if _, err = tx.Exec(ctx, `DELETE FROM wallet.cash_reservation_authorizations WHERE reservation_id=$1`, placed.CashWalletDebit.ReservationID); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(ctx, `SET LOCAL ROLE planext4u_admin_runtime`); err != nil {
			t.Fatal(err)
		}
		var outcome string
		if err = tx.QueryRow(ctx, erase, tenant, subject, change, evidence, catalog).Scan(&outcome); err != nil || outcome != "BLOCKED" {
			t.Fatalf("missing cash purchase consent was accepted: %s, %v", outcome, err)
		}
		if err = tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
	}
	hold := uuid.NewString()
	setHold("IN", "transaction.saved_addresses", hold, true)
	checkErasure("BLOCKED")
	setHold("IN", "transaction.saved_addresses", hold, false)
	checkErasure("ERASED_RETAINING_HISTORY")
	checkErasure("ERASED_RETAINING_HISTORY")
	var productFingerprint string
	var proofVersion *int16
	var cashVersion, shippedVersion, zeroPointsVersion *bool
	if err := commerceOwner.QueryRow(ctx, `SELECT retained_product_history_fingerprint,retained_product_history_proof_version,
		retained_product_history_cash,retained_product_history_shipments,retained_product_history_zero_points
		FROM commerce.saved_address_erasure_receipts WHERE change_id=$1`, change).
		Scan(&productFingerprint, &proofVersion, &cashVersion, &shippedVersion, &zeroPointsVersion); err != nil || len(productFingerprint) != 64 {
		t.Fatalf("immutable product fingerprint unavailable: %v", err)
	}
	if shippedVersion != nil || (zeroPointsVersion != nil) != zeroPoints {
		t.Fatal("product receipt used an unexpected proof marker")
	}
	if zeroPoints {
		if !*zeroPointsVersion || priorFingerprint != nil || proofVersion != nil || cashVersion != nil {
			t.Fatal("zero-remainder points receipt did not use its distinct proof version")
		}
	} else if cashMinor > 0 {
		if cashVersion == nil || !*cashVersion || proofVersion != nil || priorFingerprint != nil {
			t.Fatal("cash receipt did not use its distinct proof version")
		}
	} else if points > 0 {
		if proofVersion == nil || *proofVersion != 2 || priorFingerprint != nil || cashVersion != nil {
			t.Fatal("points receipt did not use its distinct proof version")
		}
	} else if proofVersion != nil || cashVersion != nil || priorFingerprint == nil || *priorFingerprint != productFingerprint {
		t.Fatal("original provider-only digest or version changed")
	}
	if _, found, err := f.store.Address(f.scope, address); err != nil || found {
		t.Fatalf("separable address persisted: found=%t err=%v", found, err)
	}
	if replay, found, err := f.store.LoadPlace(f.scope, f.key, f.quote.ID+"\x00"+string(method)); err != nil || !found || replay.Order.ID != current.ID || replay.Quote.Address.ID != address {
		t.Fatalf("purchased quote or original placement changed: found=%t err=%v", found, err)
	}
	if cashMinor > 0 {
		var purchasedUntouched bool
		if err := commerceOwner.QueryRow(ctx, `SELECT q.snapshot?'address' AND q.address_retired_at IS NULL AND NOT (q.id=ANY(m.quote_ids))
			FROM commerce.checkout_quotes q CROSS JOIN commerce.saved_address_restore_manifests m WHERE q.id=$1 AND m.change_id=$2`,
			f.quote.ID, change).Scan(&purchasedUntouched); err != nil || !purchasedUntouched {
			t.Fatalf("purchased cash quote appeared in the erasure manifest: %v", err)
		}
	}
	if got, err := f.orders.Get(orderScope(f.scope), current.ID); err != nil || got.Revision != current.Revision || got.Status != order.StatusCompleted {
		t.Fatalf("closed order changed: status=%s err=%v", got.Status, err)
	}

	const reapply = `SELECT commerce.reapply_restored_saved_address_erasure($1,'IN',$2,$3)`
	assertRestore := func(row pgx.Row, want string) {
		t.Helper()
		var got string
		if err := row.Scan(&got); err != nil || got != want {
			t.Fatalf("product restore=%q want %q: %v", got, want, err)
		}
	}
	restore, err := root.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer restore.Rollback(ctx)
	if _, err = restore.Exec(ctx, `ALTER TABLE commerce.customer_addresses DISABLE TRIGGER address_erasure_scope_fence`); err != nil {
		t.Fatal(err)
	}
	if _, err = restore.Exec(ctx, `INSERT INTO commerce.customer_addresses(id,tenant_id,country,customer_identity_id,label,line1,postal_code,locality,active,serviceable,created_at,updated_at)
		VALUES($1,$2,'IN',$3,'Synthetic restore','Restored private street','600001','Synthetic city',true,true,$4,$4)`, address, tenant, subject, old); err != nil {
		t.Fatal(err)
	}
	if _, err = restore.Exec(ctx, `ALTER TABLE commerce.customer_addresses ENABLE TRIGGER address_erasure_scope_fence`); err != nil {
		t.Fatal(err)
	}
	if err = restore.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	hold = uuid.NewString()
	setHold("GLOBAL", "*", hold, true)
	assertRestore(commerceOwner.QueryRow(ctx, reapply, tenant, subject, change), "BLOCKED")
	setHold("GLOBAL", "*", hold, false)
	mutations := []struct{ query, target string }{
		{`UPDATE fulfillment.delivery_sync_outbox SET completed_at=completed_at+interval '1 second' WHERE task_id=$1 AND payload->>'status'='DELIVERED'`, task},
		{`UPDATE ordering.timeline_events SET reason='different historical receipt' WHERE order_id=$1 AND status='COMPLETED'`, current.ID},
	}
	paymentMutation := `UPDATE payment.outcome_deliveries SET updated_at=updated_at+interval '1 second' WHERE payment_id=$1`
	if method == payment.MethodWallet {
		paymentMutation = `UPDATE payment.payments SET updated_at=updated_at+interval '1 second' WHERE id=$1`
	}
	mutations = append(mutations, struct{ query, target string }{paymentMutation, placed.Payment.ID})
	if points > 0 {
		mutations = append(mutations, struct{ query, target string }{
			`UPDATE wallet.debit_allocations SET refunded_points=1 WHERE debit_entry_id=$1`, placed.WalletDebit.ID,
		}, struct{ query, target string }{
			`UPDATE wallet.credit_lots SET expires_at=expires_at+interval '1 second'
			 WHERE ledger_entry_id IN (SELECT credit_entry_id FROM wallet.debit_allocations WHERE debit_entry_id=$1)`, placed.WalletDebit.ID,
		}, struct{ query, target string }{
			`WITH altered AS (UPDATE wallet.ledger_entries SET request_fingerprint=repeat('b',64) WHERE id=$1 RETURNING id)
			 UPDATE wallet.point_purchase_authorizations SET request_fingerprint=repeat('b',64) WHERE debit_entry_id IN (SELECT id FROM altered)`, placed.WalletDebit.ID,
		})
	}
	if cashMinor > 0 {
		mutations = append(mutations, struct{ query, target string }{
			`UPDATE payment.outcome_deliveries SET updated_at=updated_at+interval '1 second' WHERE payment_id=$1`, fundingPaymentID,
		}, struct{ query, target string }{
			`UPDATE wallet.cash_commands SET fingerprint=repeat('b',64) WHERE result->>'id'=$1`, placed.CashWalletDebit.ID,
		})
	}
	for _, mutation := range mutations {
		tx, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if changed, err := tx.Exec(ctx, mutation.query, mutation.target); err != nil || changed.RowsAffected() != 1 {
			t.Fatalf("restore mutation did not change exactly one owner record: %v", err)
		}
		if _, err = tx.Exec(ctx, `SET LOCAL ROLE planext4u_commerce_owner`); err != nil {
			tx.Rollback(ctx)
			t.Fatal(err)
		}
		assertRestore(tx.QueryRow(ctx, reapply, tenant, subject, change), "BLOCKED")
		if err = tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
	}
	var remains bool
	if err = commerceOwner.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM commerce.customer_addresses WHERE id=$1)`, address).Scan(&remains); err != nil || !remains {
		t.Fatalf("failed reapply changed the restored row: %v", err)
	}
	assertRestore(commerceOwner.QueryRow(ctx, reapply, tenant, subject, change), "VERIFIED")
	assertRestore(commerceOwner.QueryRow(ctx, reapply, tenant, subject, change), "VERIFIED")
	if err = commerceOwner.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM commerce.customer_addresses WHERE id=$1)`, address).Scan(&remains); err != nil || remains {
		t.Fatalf("exact restored row survived owner reapply: %v", err)
	}
	migrationRoot := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if migrationRoot == "" {
		migrationRoot = "../../migrations"
	}
	if !zeroPoints {
		// Previously issued receipts survive removal of V5 and any other
		// unneeded proof format, with their original digest still usable.
		tx, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		filenames := []string{"000022_saved_address_zero_product_restore.down.sql"}
		if cashMinor == 0 {
			filenames = append(filenames, "000021_saved_address_shipped_product_restore.down.sql",
				"000020_saved_address_cash_product_restore.down.sql")
		}
		if cashMinor == 0 && points == 0 {
			filenames = append(filenames, "000019_saved_address_points_product_restore.down.sql")
		}
		for _, filename := range filenames {
			down, err := os.ReadFile(filepath.Join(migrationRoot, "commerce", filename))
			if err != nil {
				t.Fatal(err)
			}
			if _, err = tx.Exec(ctx, string(down)); err != nil {
				t.Fatal(err)
			}
		}
		var restoredFingerprint string
		if err = tx.QueryRow(ctx, `SELECT retained_product_history_fingerprint FROM commerce.saved_address_erasure_receipts
			WHERE change_id=$1`, change).Scan(&restoredFingerprint); err != nil || restoredFingerprint != productFingerprint {
			t.Fatalf("rollback changed the original receipt: %v", err)
		}
		if _, err = tx.Exec(ctx, `SET LOCAL ROLE planext4u_commerce_owner`); err != nil {
			t.Fatal(err)
		}
		assertRestore(tx.QueryRow(ctx, reapply, tenant, subject, change), "VERIFIED")
		if err = tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
	}
	filename, reason := "000018_saved_address_exact_product_restore.down.sql", "cannot discard saved address product closure evidence"
	if zeroPoints {
		filename, reason = "000022_saved_address_zero_product_restore.down.sql", "cannot discard saved address zero points product closure evidence"
	} else if cashMinor > 0 {
		filename, reason = "000020_saved_address_cash_product_restore.down.sql", "cannot discard saved address cash product closure evidence"
	} else if points > 0 {
		filename, reason = "000019_saved_address_points_product_restore.down.sql", "cannot discard saved address points product closure evidence"
	}
	down, err := os.ReadFile(filepath.Join(migrationRoot, "commerce", filename))
	if err != nil {
		t.Fatal(err)
	}
	rollback, err := root.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollback.Rollback(ctx)
	if _, err := rollback.Exec(ctx, string(down)); err == nil || !strings.Contains(err.Error(), reason) {
		t.Fatalf("rollback could discard committed product proof: %v", err)
	}
}
