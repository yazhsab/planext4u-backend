//go:build integration

package checkout

import (
	"bytes"
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/commerce"
	"github.com/yazhsab/planext4u-backend/internal/deliverysync"
	"github.com/yazhsab/planext4u-backend/internal/food"
	"github.com/yazhsab/planext4u-backend/internal/fulfillment"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/walletcash"
)

type multiProductCatalog map[string]commerce.VariantSnapshot

func (c multiProductCatalog) Resolve(_ context.Context, _ commerce.Scope, variant string) (commerce.VariantSnapshot, error) {
	value, ok := c[variant]
	if !ok {
		return commerce.VariantSnapshot{}, commerce.ErrInvalidRequest
	}
	return value, nil
}

func TestPostgresSavedAddressMultiMerchantProductErasureAndRestore(t *testing.T) {
	testSavedAddressMultiMerchantProductErasureAndRestore(t, "SAVED_ADDRESS_MULTI_PRODUCT_ERASURE_DATABASE_TEST_URL", false, 0, 0)
}

func TestPostgresSavedAddressZeroShippedProductErasureAndRestore(t *testing.T) {
	testSavedAddressMultiMerchantProductErasureAndRestore(t, "SAVED_ADDRESS_ZERO_SHIPPED_PRODUCT_ERASURE_DATABASE_TEST_URL", true, 0, 0)
}

func TestPostgresSavedAddressCashShippedProductErasureAndRestore(t *testing.T) {
	const env = "SAVED_ADDRESS_CASH_SHIPPED_PRODUCT_ERASURE_DATABASE_TEST_URL"
	for _, variant := range []struct {
		name         string
		cash, points int64
	}{
		{"cash-only", 28114, 0}, {"cash-points-and-hosted", 4000, 400}, {"cash-and-points-zero", 27714, 400},
	} {
		t.Run(variant.name, func(t *testing.T) {
			testSavedAddressMultiMerchantProductErasureAndRestore(t, env, false, variant.cash, variant.points)
		})
	}
}
func testSavedAddressMultiMerchantProductErasureAndRestore(t *testing.T, env string, zeroRemainder bool, cashMinor, cashPoints int64) {
	t.Helper()
	if dsn := os.Getenv(env); dsn != "" {
		target, err := url.Parse(dsn)
		if err != nil || (target.Hostname() != "127.0.0.1" && target.Hostname() != "localhost") ||
			!strings.HasPrefix(target.Path, "/p4u_authority_") {
			t.Fatal("shipped product erasure requires a disposable local authority database")
		}
	}
	ctx, root := integrationfixture.Database(t, env)
	transaction := integrationfixture.RuntimePool(t, ctx, root, "planext4u_transaction_runtime")
	admin := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_runtime")
	owner := integrationfixture.RuntimePool(t, ctx, root, "planext4u_commerce_owner")
	riderRuntime := integrationfixture.RuntimePool(t, ctx, root, "planext4u_fulfillment_runtime")
	var now time.Time
	if err := root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		t.Fatal(err)
	}
	f := newPGPlaceFixtureAt(t, root, transaction, now.UTC().Truncate(time.Second).Add(123450*time.Microsecond), 0, 7*time.Second)
	f.service.deps.RequirePointConsent = true
	tenant, subject, address := f.scope.TenantID, f.scope.CustomerID, f.quote.Address.ID
	addressQuote := f.quote
	step := func() { f.advance(20 * time.Millisecond) }
	var fundingPaymentID string
	if cashMinor > 0 {
		// Odd fee amounts exercise the real deterministic vendor rounding.
		f.service.config.Policies[0].PlatformFeeMinor = 101
		f.service.config.Slots[0].Fee.AmountMinor = 13
		cash := integrationfixture.CashWallet(t, ctx, root, f.payments, f.clock)
		f.service.deps.CashWallet = cash
		f.service.deps.Payers = refillReviewPayer(func(context.Context, Scope) (payment.Payer, error) {
			return payment.Payer{Name: "Synthetic product purchaser", Email: "synthetic-probe@example.test"}, nil
		})
		topup, _, err := cash.CreateTopup(ctx, cashScope(f.scope), "cash-shipment-funding-"+uuid.NewString(),
			walletcash.TopupRequest{AmountMinor: 30000, Currency: "INR", PaymentMethod: payment.MethodRazorpay})
		if err != nil || topup.Payment == nil {
			t.Fatalf("initialize synthetic Cash Wallet funding: %v", err)
		}
		fundingPaymentID = topup.Payment.ID
		f.capture(t, *topup.Payment)
		if count, err := f.payments.ProcessOutcomes(ctx, 1, func(ctx context.Context, _ string, paid payment.Payment) error {
			return cash.ApplyProviderOutcome(ctx, paid)
		}); err != nil || count != 1 {
			t.Fatalf("acknowledge actual Cash Wallet funding: %d %v", count, err)
		}
	}
	key := func() string { return "shipped-proof-" + uuid.NewString() }
	const fullShipmentPoints = 18000
	if zeroRemainder {
		if _, _, err := f.points.Credit(walletScope(f.scope), key(), "FIXTURE", "synthetic-shipped-balance", fullShipmentPoints, f.clock().Add(24*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := root.Exec(ctx, statement, args...); err != nil {
			t.Fatal(err)
		}
	}
	var ready bool
	if err := admin.QueryRow(ctx, `SELECT commerce.saved_address_erasure_ready()`).Scan(&ready); err != nil || !ready {
		t.Fatalf("shipped erasure owner contract is not ready: %v", err)
	}
	var firstAddress, originalAddressReplay, originalUnusedQuote, originalQuoteReplay []byte
	if err := root.QueryRow(ctx, `SELECT to_jsonb(a),to_jsonb(c),to_jsonb(q),to_jsonb(qc)
		FROM commerce.customer_addresses a JOIN commerce.checkout_commands c ON (c.tenant_id,c.country,c.customer_identity_id)=(a.tenant_id,a.country,a.customer_identity_id)
		AND c.command_type='ADDRESS_CREATE' AND c.response_payload->>'id'=a.id::text
		JOIN commerce.checkout_quotes q ON q.id=$2 JOIN commerce.checkout_commands qc
		ON (qc.tenant_id,qc.country,qc.customer_identity_id)=(a.tenant_id,a.country,a.customer_identity_id)
		AND qc.command_type='QUOTE' AND qc.response_payload->>'id'=q.id::text WHERE a.id=$1`, address, addressQuote.ID).
		Scan(&firstAddress, &originalAddressReplay, &originalUnusedQuote, &originalQuoteReplay); err != nil {
		t.Fatal(err)
	}

	// Price through the actual Cart, Checkout, Inventory and Payment owners.
	// The catalog resolver supplies two immutable synthetic catalog variants.
	line := f.quote.Items[0]
	second := commerce.VariantSnapshot{VariantID: uuid.NewString(), ItemID: uuid.NewString(), VendorID: uuid.NewString(),
		ItemName: "Second synthetic merchant", VariantName: "Standard", UnitPrice: commerce.Money{AmountMinor: 8000, Currency: "INR"},
		Available: true, Stock: 10, MaxPerOrder: 5}
	exec(`INSERT INTO inventory.stock(tenant_id,country,variant_id,available_quantity,revision,updated_at) VALUES($1,'IN',$2,10,1,$3)`, tenant, second.VariantID, f.clock())
	cart, err := commerce.NewPostgresService(transaction, multiProductCatalog{line.VariantID: {
		VariantID: line.VariantID, ItemID: line.ItemID, VendorID: line.VendorID, ItemName: line.ItemName, VariantName: line.VariantName,
		UnitPrice: line.UnitPrice, Available: true, Stock: 10, MaxPerOrder: 5,
	}, second.VariantID: second}, f.clock)
	if err != nil {
		t.Fatal(err)
	}
	f.service.deps.Cart = cart
	cartScope := commerce.Scope{TenantID: tenant, Country: "IN", CustomerID: subject}
	initialQuantity := 1
	if cashMinor > 0 {
		initialQuantity = 2
	}
	basket, _, err := cart.Change(ctx, cartScope, key(), 0, line.VariantID, initialQuantity)
	if err != nil {
		t.Fatal(err)
	}
	type purchase struct {
		quote     Quote
		key       string
		placement PlaceResult
	}
	buy := func(revision, points int64, shipments int, method payment.Method, cashAmount int64) purchase {
		t.Helper()
		step()
		q, _, err := f.service.Quote(ctx, f.scope, key(), QuoteRequest{CartRevision: revision, AddressID: address,
			DeliverySlot: addressQuote.Delivery.ID, WalletPoints: points, CashWalletMinor: cashAmount})
		if err != nil || q.WalletPointsRedeemed != points {
			t.Fatalf("price exact points tender: points=%d err=%v", q.WalletPointsRedeemed, err)
		}
		initial := order.StatusPendingPayment
		if method == payment.MethodWallet {
			initial = order.StatusPlaced
			if q.Total.AmountMinor != 0 || len(q.PaymentMethods) != 1 || q.PaymentMethods[0] != payment.MethodWallet {
				t.Fatal("normal quote did not restrict zero-remainder checkout to WALLET")
			}
		} else if q.Total.AmountMinor <= 0 {
			t.Fatal("normal hosted quote did not retain a positive remainder")
		}
		placeKey := key()
		p, _, err := f.service.Place(ctx, f.scope, placeKey, q.ID, method)
		if err != nil || p.Order.Status != initial || len(p.Order.Shipments) != shipments ||
			p.Payment.Amount.AmountMinor != q.Total.AmountMinor || p.Payment.Method != method {
			t.Fatalf("normal product placement: status=%s shipments=%d err=%v", p.Order.Status, len(p.Order.Shipments), err)
		}
		if points > 0 && (p.WalletDebit == nil || p.WalletDebit.DeltaPoints != -points) {
			t.Fatal("checkout did not write the exact consent-authorized debit")
		}
		if cashAmount > 0 {
			if q.CashWalletApplied == nil || q.CashWalletApplied.AmountMinor != cashAmount ||
				p.CashWalletDebit == nil || p.CashWalletDebit.DeltaMinor != -cashAmount || p.Order.Snapshot.CashTender == nil {
				t.Fatal("normal order missing exact Cash Wallet debit")
			}
			var shipCash int64
			for _, part := range p.Order.Shipments {
				if part.CashWalletApplied == nil {
					t.Fatal("shipment missing its cash allocation")
				}
				shipCash += part.CashWalletApplied.AmountMinor
			}
			if shipCash != cashAmount {
				t.Fatal("shipments do not conserve exact tender")
			}
		}
		step()
		if method == payment.MethodWallet {
			for _, shipment := range p.Order.Shipments {
				if shipment.AmountDue.AmountMinor != 0 || (cashAmount == 0 && shipment.WalletPoints <= 0) {
					t.Fatal("points did not cover the exact amount of every merchant shipment")
				}
			}
		} else {
			f.capture(t, p.Payment)
			if count, err := f.payments.ProcessOutcomes(ctx, 1, f.service.ApplyProviderOutcome); err != nil || count != 1 {
				t.Fatalf("signed checkout capture acknowledgement: count=%d err=%v", count, err)
			}
		}
		if count, err := f.service.RecoverPayments(ctx, 1); err != nil || count != 1 {
			t.Fatalf("actual checkout recovery: count=%d err=%v", count, err)
		}
		return purchase{q, placeKey, p}
	}
	bought := []purchase{buy(basket.Revision, 0, 0, payment.MethodRazorpay, 0)}
	basket, _, err = cart.Change(ctx, cartScope, key(), basket.Revision, second.VariantID, 1)
	if err != nil {
		t.Fatal(err)
	}
	bought = append(bought, buy(basket.Revision, 0, 2, payment.MethodRazorpay, 0))
	if cashMinor > 0 {
		method := payment.MethodRazorpay
		if cashMinor+cashPoints == 28114 {
			method = payment.MethodWallet
		}
		bought = append(bought, buy(basket.Revision, cashPoints, 2, method, cashMinor))
	} else if zeroRemainder {
		bought = append(bought, buy(basket.Revision, fullShipmentPoints, 2, payment.MethodWallet, 0))
	} else {
		bought = append(bought, buy(basket.Revision, 400, 2, payment.MethodRazorpay, 0))
	}

	rider, territory := uuid.NewString(), uuid.NewString()
	exec(`INSERT INTO fulfillment.policies(tenant_id,country,version,offer_ttl_seconds,location_ttl_seconds,
		chat_after_delivery_seconds,settlement_cooling_seconds,commission_basis_points,tax_basis_points,updated_at)
		VALUES($1,'IN','synthetic-shipped-product',60,60,60,0,0,0,$2)`, tenant, now)
	exec(`INSERT INTO fulfillment.rider_profiles(id,tenant_id,country,rider_identity_id,revision,status,full_name,phone_masked,vehicle_type,vehicle_number,
		bank_reference,bank_status,zones,max_concurrent,documents,created_at,updated_at)
		VALUES(gen_random_uuid(),$1,'IN',$2,1,'APPROVED','Synthetic rider','****0001','BIKE','SYNTHETIC',
		'synthetic-bank','VERIFIED',ARRAY['600001'],2,'[]',$3,$3)`, tenant, rider, now)
	riders, err := fulfillment.NewPostgresService(riderRuntime, f.clock)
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
	riders.SetDispatchAuthority(bridge)
	riderActor := fulfillment.Actor{TenantID: tenant, Country: "IN", Subject: rider, Roles: []string{"RIDER"}}
	dispatch := fulfillment.Actor{TenantID: tenant, Country: "IN", Subject: uuid.NewString(), Roles: []string{"DISPATCH"}, MFAVerified: true}
	if _, _, err = riders.StartDuty(riderActor, key(), "600001"); err != nil {
		t.Fatal(err)
	}
	var lastTask, lastShipment string
	for _, b := range bought {
		id := b.placement.Order.ID
		orderScope := orderScope(f.scope)
		current, err := f.orders.Get(orderScope, id)
		if err != nil || current.Status != order.StatusPlaced {
			t.Fatalf("read original purchased order: %v", err)
		}
		deliver := func(shipment, vendor string) {
			t.Helper()
			for _, status := range []order.Status{order.StatusAccepted, order.StatusPacking, order.StatusReadyForHandover} {
				step()
				if shipment == "" {
					current, _, err = f.orders.Transition(orderScope, key(), id, current.Revision, status, "VENDOR", "Synthetic preparation")
				} else {
					var part order.Shipment
					part, err = f.orders.GetShipment(orderScope, id, shipment)
					if err == nil {
						current, _, err = f.orders.TransitionShipment(orderScope, key(), id, shipment, part.Revision, status, "VENDOR", "Synthetic preparation")
					}
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			taskID, photo := uuid.NewString(), uuid.NewString()
			step()
			task, err := riders.SeedTask(dispatch, fulfillment.TaskSeed{ID: taskID, OrderID: id, ShipmentID: shipment,
				OrderType: "PRODUCT", RegionID: "CHENNAI", TerritoryID: territory, ZoneID: "600001", DistanceMeters: 500,
				Earning: fulfillment.Money{AmountMinor: 3000, Currency: "INR"}, DeliveryOTP: "123456", CustomerID: subject, CounterpartyID: vendor,
				Pickup:  fulfillment.Stop{Label: "Synthetic pickup", AddressToken: "pickup_token", Point: fulfillment.Point{Latitude: 13.0827, Longitude: 80.2707}},
				Dropoff: fulfillment.Stop{Label: "Synthetic dropoff", AddressToken: address, Point: fulfillment.Point{Latitude: 13.083, Longitude: 80.271}}})
			if err != nil {
				t.Fatal(err)
			}
			task, _, err = riders.OfferTask(dispatch, key(), taskID, task.Revision)
			if err != nil {
				t.Fatal(err)
			}
			step()
			task, _, err = riders.AcceptOffer(riderActor, key(), taskID, task.Revision)
			if err != nil {
				t.Fatal(err)
			}
			step()
			task, _, err = riders.MarkPickedUp(riderActor, key(), taskID, task.Revision)
			if err != nil {
				t.Fatal(err)
			}
			step()
			riders.SetMediaValidator(productErasureMediaFixture{tenant, rider, taskID, photo})
			integrationfixture.ReadyDeliveryPhoto(t, ctx, root, tenant, "IN", rider, taskID, photo, f.clock())
			if _, _, err = riders.CompleteDelivery(riderActor, key(), taskID, task.Revision,
				fulfillment.CompletionRequest{OTP: "123456", BlurredPhotoAssetID: photo}); err != nil {
				t.Fatal(err)
			}
			step()
			if count, err := riders.ProcessDeliveryEvents(ctx, bridge, 10); err != nil || count != 3 {
				t.Fatalf("acknowledge merchant delivery: count=%d err=%v", count, err)
			}
			lastTask, lastShipment = taskID, shipment
		}
		if len(current.Shipments) == 0 {
			deliver("", current.Snapshot.Lines[0].VendorID)
		} else {
			for _, part := range current.Shipments {
				deliver(part.ID, part.VendorID)
			}
		}
		current, err = f.orders.Get(orderScope, id)
		if err != nil || current.Status != order.StatusDeliveredPendingConfirmation {
			t.Fatalf("delivered product did not retain independent merchant states: %v", err)
		}
		step()
		if _, _, err = f.orders.Transition(orderScope, key(), id, current.Revision, order.StatusCompleted, "CUSTOMER", "Synthetic confirmation"); err != nil {
			t.Fatal(err)
		}
	}
	for {
		var mature bool
		if err = root.QueryRow(ctx, `SELECT clock_timestamp()>=greatest($1::timestamptz,$2::timestamptz)`, bought[len(bought)-1].quote.ExpiresAt, f.clock()).Scan(&mature); err != nil {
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

	evidence, requester, approver := uuid.NewString(), uuid.NewString(), uuid.NewString()
	change, correlation := "change-"+strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", ""), uuid.NewString()
	catalog := strings.Repeat("a", 64)
	exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'synthetic',$1,$3)`, subject, tenant, now)
	exec(`INSERT INTO identity.account_deletion_requests(id,identity_id,status,requested_at,effective_at)
		VALUES(gen_random_uuid(),$1,'SCHEDULED',$2,clock_timestamp()-interval '1 second')`, subject, now.Add(-time.Hour))
	const register = `INSERT INTO configuration.erasure_registry_versions
		(tenant_id,jurisdiction,kind,entity_id,revision,active,subject_id,field_id,evidence_id,terms,change_id,
		 fingerprint,action,issuing_country,requested_by,approved_by,created_at)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,gen_random_uuid(),$11,$12,'IN',$13,$14,clock_timestamp())`
	const head = `INSERT INTO configuration.erasure_registry_heads(tenant_id,jurisdiction,kind,entity_id,revision)
		VALUES($1,$2,$3,$4,$5) ON CONFLICT(tenant_id,jurisdiction,kind,entity_id) DO UPDATE SET revision=EXCLUDED.revision`
	exec(register, tenant, "IN", "EVIDENCE", evidence, 1, true, "", "", "", `{}`, catalog, "REGISTER_ERASURE_EVIDENCE", requester, approver)
	exec(head, tenant, "IN", "EVIDENCE", evidence, 1)
	policy := fmt.Sprintf(`{"catalog_fingerprint":"%s","rules":[{"field_id":"transaction.saved_addresses","trigger":"EFFECTIVE_ACCOUNT_DELETION","decision":"ERASE","retention_days":0}]}`, catalog)
	exec(register, tenant, "IN", "POLICY", "account-erasure", 1, true, "", "", evidence, policy, catalog, "PUBLISH_ERASURE_POLICY", requester, approver)
	exec(head, tenant, "IN", "POLICY", "account-erasure", 1)
	exec(`INSERT INTO admin.changes(id,revision,tenant_id,country,command,risk,status,requested_by,approved_by,created_at,updated_at)
		VALUES($1,2,$2,'IN',jsonb_build_object('domain','POLICY','action','ERASE_SAVED_ADDRESSES','target_id',$3::text,'correlation_id',$4::text,
		'payload',jsonb_build_object('jurisdiction','IN','expected_revision',1,'evidence_id',$5::text)),'HIGH','EXECUTED',$6,$7,now(),now())`,
		change, tenant, subject, correlation, evidence, requester, approver)
	exec(`INSERT INTO admin.operation_events(tenant_id,country,actor_id,action,target_id,outcome,reason,correlation_id,created_at)
		VALUES($1,'IN',$2,'POLICY.ERASE_SAVED_ADDRESSES',$3,'SUCCEEDED','FOUR_EYES_APPROVED',$4,clock_timestamp())`, tenant, approver, subject, correlation)
	hold := func(jurisdiction, field, id string, active bool) {
		t.Helper()
		revision, action := 1, "PLACE_ERASURE_HOLD"
		if !active {
			revision, action = 2, "RELEASE_ERASURE_HOLD"
		}
		exec(register, tenant, jurisdiction, "HOLD", id, revision, active, subject, field, evidence, `{}`, catalog, action, requester, approver)
		exec(head, tenant, jurisdiction, "HOLD", id, revision)
	}
	const erase = `SELECT commerce.execute_saved_address_erasure($1,'IN',$2,$3,1,$4,$5)`
	const reapply = `SELECT commerce.reapply_restored_saved_address_erasure($1,'IN',$2,$3)`
	check := func(row pgx.Row, want string) {
		t.Helper()
		var outcome string
		if err := row.Scan(&outcome); err != nil || outcome != want {
			t.Fatalf("shipped erasure or restore=%q want %q: %v", outcome, want, err)
		}
	}
	if cashMinor > 0 {
		orderingOwner := integrationfixture.RuntimePool(t, ctx, root, "planext4u_ordering_owner")
		var saved []byte
		if err = root.QueryRow(ctx, `SELECT checkout_snapshot FROM ordering.orders WHERE id=$1`, bought[2].placement.Order.ID).Scan(&saved); err != nil {
			t.Fatal(err)
		}
		const exact = `SELECT ordering.saved_address_cash_shipment_tender($1::jsonb)`
		var proof []byte
		if err = orderingOwner.QueryRow(ctx, exact, saved).Scan(&proof); err != nil || len(proof) == 0 {
			t.Fatalf("real merchant cash proof absent: %v", err)
		}
		const redistribute = `SELECT ordering.saved_address_cash_shipment_tender(jsonb_set(jsonb_set($1::jsonb,
            '{cash_tender,units,0,amounts_minor,0}',to_jsonb(($1::jsonb #>> '{cash_tender,units,0,amounts_minor,0}')::int+1)),
            '{cash_tender,units,1,amounts_minor,0}',to_jsonb(($1::jsonb #>> '{cash_tender,units,1,amounts_minor,0}')::int-1)))`
		const wrongFeeVendor = `SELECT ordering.saved_address_cash_shipment_tender(jsonb_set($1::jsonb,'{cash_tender,fees,0,vendor_id}',
            $1::jsonb #> '{cash_tender,fees,1,vendor_id}'))`
		for _, query := range []string{redistribute, wrongFeeVendor} {
			if err = orderingOwner.QueryRow(ctx, query, saved).Scan(&proof); err != nil || proof != nil {
				t.Fatalf("altered cash allocations accepted: %v", err)
			}
		}
		if _, err = transaction.Exec(ctx, exact, saved); err == nil {
			t.Fatal("transaction runtime gained Ordering private proof")
		}
	}

	countryHold := uuid.NewString()
	hold("IN", "transaction.saved_addresses", countryHold, true)
	check(admin.QueryRow(ctx, erase, tenant, subject, change, evidence, catalog), "BLOCKED")
	hold("IN", "transaction.saved_addresses", countryHold, false)
	blocked := func(role, statement, target string, restore bool) {
		t.Helper()
		tx, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if result, err := tx.Exec(ctx, statement, target); err != nil || result.RowsAffected() != 1 {
			t.Fatalf("alter exact synthetic evidence row: %v", err)
		}
		if _, err = tx.Exec(ctx, "SET LOCAL ROLE "+pgx.Identifier{role}.Sanitize()); err != nil {
			t.Fatal(err)
		}
		if restore {
			check(tx.QueryRow(ctx, reapply, tenant, subject, change), "BLOCKED")
		} else {
			check(tx.QueryRow(ctx, erase, tenant, subject, change, evidence, catalog), "BLOCKED")
		}
	}
	blocked("planext4u_admin_runtime", `DELETE FROM ordering.shipments WHERE id=$1`, lastShipment, false)
	blocked("planext4u_admin_runtime", `UPDATE fulfillment.delivery_sync_outbox SET completed_at=NULL WHERE task_id=$1 AND payload->>'status'='DELIVERED'`, lastTask, false)
	if bought[2].placement.WalletDebit != nil {
		blocked("planext4u_admin_runtime", `DELETE FROM wallet.point_purchase_authorizations WHERE debit_entry_id=$1`, bought[2].placement.WalletDebit.ID, false)
	}
	if cashMinor > 0 {
		blocked("planext4u_admin_runtime", `DELETE FROM wallet.cash_reservation_authorizations WHERE reservation_id=$1`,
			bought[2].placement.CashWalletDebit.ReservationID, false)
		blocked("planext4u_admin_runtime", `UPDATE payment.outcome_deliveries SET acknowledged_generation=0,next_attempt_at=clock_timestamp() WHERE payment_id=$1`, fundingPaymentID, false)
	}
	if zeroRemainder {
		blocked("planext4u_admin_runtime", `UPDATE payment.payments SET updated_at=updated_at+interval '1 microsecond' WHERE id=$1`, bought[2].placement.Payment.ID, false)
	}

	// Compare the retained order, payment, checkout, delivery and wallet owner
	// rows before erasure and after exact-address reapply.
	snapshot := func() []byte {
		t.Helper()
		var data []byte
		if err := root.QueryRow(ctx, `SELECT jsonb_build_array(
			(SELECT jsonb_agg(to_jsonb(o) ORDER BY id) FROM ordering.orders o WHERE tenant_id=$1),
			(SELECT jsonb_agg(to_jsonb(s) ORDER BY id) FROM ordering.shipments s WHERE tenant_id=$1),
			(SELECT jsonb_agg(to_jsonb(p) ORDER BY id) FROM payment.payments p WHERE tenant_id=$1),
			(SELECT jsonb_agg(to_jsonb(d) ORDER BY payment_id) FROM payment.outcome_deliveries d WHERE tenant_id=$1),
			(SELECT jsonb_agg(to_jsonb(t) ORDER BY id) FROM fulfillment.delivery_tasks t WHERE tenant_id=$1),
			(SELECT jsonb_agg(to_jsonb(o) ORDER BY id) FROM fulfillment.delivery_sync_outbox o WHERE tenant_id=$1),
			(SELECT jsonb_agg(to_jsonb(w) ORDER BY id) FROM wallet.ledger_entries w WHERE tenant_id=$1),
            (SELECT jsonb_agg(to_jsonb(w) ORDER BY id) FROM wallet.cash_ledger_entries w WHERE tenant_id=$1),
			(SELECT jsonb_agg(to_jsonb(w) ORDER BY debit_entry_id) FROM wallet.point_purchase_authorizations w WHERE tenant_id=$1),
			(SELECT jsonb_agg(to_jsonb(i) ORDER BY id) FROM commerce.checkout_place_intents i WHERE tenant_id=$1),
			(SELECT jsonb_agg(to_jsonb(c) ORDER BY idempotency_key) FROM commerce.checkout_commands c WHERE tenant_id=$1 AND command_type='PLACE'),
			(SELECT jsonb_agg(to_jsonb(q) ORDER BY id) FROM commerce.checkout_quotes q WHERE tenant_id=$1 AND id<>$2))`, tenant, addressQuote.ID).Scan(&data); err != nil {
			t.Fatal(err)
		}
		return data
	}
	before := snapshot()
	check(admin.QueryRow(ctx, erase, tenant, subject, change, evidence, catalog), "ERASED_RETAINING_HISTORY")
	check(admin.QueryRow(ctx, erase, tenant, subject, change, evidence, catalog), "ERASED_RETAINING_HISTORY")
	var shipped, zeroShipped, cashShipped *bool
	var receipt string
	var exclusive bool
	if err = owner.QueryRow(ctx, `SELECT retained_product_history_fingerprint,retained_product_history_shipments,
		(to_jsonb(r)->>'retained_product_history_zero_shipped')::boolean,
		(to_jsonb(r)->>'retained_product_history_cash_shipped')::boolean,
		retained_product_history_cash IS NULL AND retained_product_history_proof_version IS NULL
		AND (to_jsonb(r)->>'retained_product_history_zero_points') IS NULL
		FROM commerce.saved_address_erasure_receipts r WHERE change_id=$1`, change).Scan(&receipt, &shipped, &zeroShipped, &cashShipped, &exclusive); err != nil || len(receipt) != 64 || !exclusive {
		t.Fatalf("expected a distinct shipped receipt: %v", err)
	}
	if cashMinor > 0 {
		if shipped != nil || zeroShipped != nil || cashShipped == nil || !*cashShipped {
			t.Fatal("cash shipped receipt used the wrong immutable proof marker")
		}
	} else if cashShipped != nil || zeroRemainder && (shipped != nil || zeroShipped == nil || !*zeroShipped) ||
		!zeroRemainder && (shipped == nil || !*shipped || zeroShipped != nil) {
		t.Fatal("shipped receipt used the wrong immutable proof marker")
	}

	assertErased := func() {
		t.Helper()
		var clean bool
		if err := owner.QueryRow(ctx, `SELECT NOT EXISTS (SELECT 1 FROM commerce.customer_addresses WHERE id=$1)
			AND EXISTS (SELECT 1 FROM commerce.checkout_quotes WHERE id=$2 AND address_retired_at IS NOT NULL AND NOT snapshot?'address')
			AND EXISTS (SELECT 1 FROM commerce.checkout_commands WHERE tenant_id=$3 AND customer_identity_id=$4
				AND command_type='ADDRESS_CREATE' AND response_payload='{}' AND address_replay_retired_at IS NOT NULL)
			AND EXISTS (SELECT 1 FROM commerce.checkout_commands WHERE tenant_id=$3 AND customer_identity_id=$4
				AND command_type='QUOTE' AND response_payload->>'id'=$2::text AND NOT response_payload?'address'
				AND address_replay_retired_at IS NOT NULL)`, address, addressQuote.ID, tenant, subject).Scan(&clean); err != nil || !clean {
			t.Fatalf("separable saved address and quote/replay copies survived: %v", err)
		}
		if !bytes.Equal(snapshot(), before) {
			t.Fatal("retained ordering, checkout, delivery, wallet or payment evidence changed")
		}
	}
	assertErased()
	for _, b := range bought {
		replay, found, err := f.store.LoadPlace(f.scope, b.key, b.quote.ID+"\x00"+string(b.placement.Payment.Method))
		if err != nil || !found || replay.Order.ID != b.placement.Order.ID || replay.Quote.Address.ID != address {
			t.Fatalf("purchased quote or original placement replay changed: %v", err)
		}
	}

	// Restore the actual original rows from the pre-erasure synthetic snapshot.
	restore, err := root.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer restore.Rollback(ctx)
	for _, statement := range []string{
		`ALTER TABLE commerce.customer_addresses DISABLE TRIGGER address_erasure_scope_fence`,
		`ALTER TABLE commerce.checkout_quotes DISABLE TRIGGER address_erasure_quote_fence`,
		`ALTER TABLE commerce.checkout_commands DISABLE TRIGGER address_erasure_replay_fence`,
	} {
		if _, err = restore.Exec(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = restore.Exec(ctx, `INSERT INTO commerce.customer_addresses SELECT * FROM jsonb_populate_record(NULL::commerce.customer_addresses,$1::jsonb)`, firstAddress); err != nil {
		t.Fatal(err)
	}
	if _, err = restore.Exec(ctx, `UPDATE commerce.checkout_quotes q SET snapshot=v.snapshot,address_retired_at=v.address_retired_at
		FROM jsonb_populate_record(NULL::commerce.checkout_quotes,$1::jsonb) v WHERE q.id=v.id`, originalUnusedQuote); err != nil {
		t.Fatal(err)
	}
	for _, original := range [][]byte{originalAddressReplay, originalQuoteReplay} {
		if _, err = restore.Exec(ctx, `UPDATE commerce.checkout_commands c SET response_payload=v.response_payload,
			request_fingerprint=v.request_fingerprint,address_replay_retired_at=v.address_replay_retired_at
			FROM jsonb_populate_record(NULL::commerce.checkout_commands,$1::jsonb) v
			WHERE (c.tenant_id,c.country,c.customer_identity_id,c.command_type,c.idempotency_key)=
				(v.tenant_id,v.country,v.customer_identity_id,v.command_type,v.idempotency_key)`, original); err != nil {
			t.Fatal(err)
		}
	}
	for _, statement := range []string{
		`ALTER TABLE commerce.customer_addresses ENABLE TRIGGER address_erasure_scope_fence`,
		`ALTER TABLE commerce.checkout_quotes ENABLE TRIGGER address_erasure_quote_fence`,
		`ALTER TABLE commerce.checkout_commands ENABLE TRIGGER address_erasure_replay_fence`,
	} {
		if _, err = restore.Exec(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	if err = restore.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	globalHold := uuid.NewString()
	hold("GLOBAL", "*", globalHold, true)
	check(owner.QueryRow(ctx, reapply, tenant, subject, change), "BLOCKED")
	hold("GLOBAL", "*", globalHold, false)
	blocked("planext4u_commerce_owner", `UPDATE fulfillment.delivery_sync_outbox SET completed_at=completed_at-interval '1 microsecond'
		WHERE task_id=$1 AND payload->>'status'='DELIVERED'`, lastTask, true)
	blocked("planext4u_commerce_owner", `UPDATE ordering.shipments SET state_snapshot=jsonb_set(state_snapshot,'{proof,photo_asset_id}',to_jsonb(gen_random_uuid())) WHERE id=$1`, lastShipment, true)
	if zeroRemainder {
		blocked("planext4u_commerce_owner", `UPDATE payment.payments SET updated_at=updated_at+interval '1 microsecond' WHERE id=$1`, bought[2].placement.Payment.ID, true)
	}
	if cashMinor > 0 {
		blocked("planext4u_commerce_owner", `DELETE FROM wallet.cash_reservation_authorizations WHERE reservation_id=$1`,
			bought[2].placement.CashWalletDebit.ReservationID, true)
	}
	var restored bool
	if err = owner.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM commerce.customer_addresses WHERE id=$1)`, address).Scan(&restored); err != nil || !restored {
		t.Fatalf("blocked recovery touched the restored copy: %v", err)
	}
	check(owner.QueryRow(ctx, reapply, tenant, subject, change), "VERIFIED")
	check(owner.QueryRow(ctx, reapply, tenant, subject, change), "VERIFIED")
	assertErased()

	migrations := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if migrations == "" {
		migrations = "../../migrations"
	}
	if cashMinor > 0 {
		blocked("planext4u_commerce_owner", `DELETE FROM wallet.cash_reservation_authorizations WHERE reservation_id=$1`,
			bought[2].placement.CashWalletDebit.ReservationID, true)
	}
	if !zeroRemainder && cashMinor == 0 {
		var zeroShippedInstalled bool
		if err = root.QueryRow(ctx, `SELECT to_regprocedure(
			'commerce.saved_address_zero_shipped_product_fingerprint(uuid,text,uuid,timestamptz)') IS NOT NULL`).Scan(&zeroShippedInstalled); err != nil {
			t.Fatal(err)
		}
		if zeroShippedInstalled {
			tx, err := root.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			down, err := os.ReadFile(filepath.Join(migrations, "commerce", "000023_saved_address_zero_shipped_product_restore.down.sql"))
			if err != nil {
				t.Fatal(err)
			}
			if _, err = tx.Exec(ctx, string(down)); err != nil {
				t.Fatal(err)
			}
			if _, err = tx.Exec(ctx, `SET LOCAL ROLE planext4u_commerce_owner`); err != nil {
				t.Fatal(err)
			}
			var priorReceipt string
			if err = tx.QueryRow(ctx, `SELECT retained_product_history_fingerprint FROM commerce.saved_address_erasure_receipts
				WHERE change_id=$1`, change).Scan(&priorReceipt); err != nil || priorReceipt != receipt {
				t.Fatalf("V6 rollback changed a V4 receipt: %v", err)
			}
			check(tx.QueryRow(ctx, reapply, tenant, subject, change), "VERIFIED")
			if err = tx.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
		}
	}
	filename, refusal := "000021_saved_address_shipped_product_restore.down.sql", "cannot discard saved address shipped product closure evidence"
	if cashMinor > 0 {
		filename, refusal = "000024_saved_address_cash_shipped_product_restore.down.sql", "cannot discard saved address cash shipped product closure evidence"
	} else if zeroRemainder {
		filename, refusal = "000023_saved_address_zero_shipped_product_restore.down.sql", "cannot discard saved address zero shipped product closure evidence"
	}
	down, err := os.ReadFile(filepath.Join(migrations, "commerce", filename))
	if err != nil {
		t.Fatal(err)
	}
	reverse, err := root.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer reverse.Rollback(ctx)
	if _, err = reverse.Exec(ctx, string(down)); err == nil || !strings.Contains(err.Error(), refusal) {
		t.Fatalf("rollback could discard a committed shipped proof: %v", err)
	}
}
