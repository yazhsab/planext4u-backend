//go:build integration

package franchise

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/financial"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/order"
)

type revenueFixture struct {
	t                *testing.T
	ctx              context.Context
	pool, restricted *pgxpool.Pool
	service          *Service
	a                Authorization
	now, completed   time.Time
	customer, micro  string
}

func newRevenueFixture(t *testing.T) *revenueFixture {
	t.Helper()
	raw := os.Getenv("FRANCHISE_REVENUE_DATABASE_TEST_URL")
	if raw == "" {
		t.Skip("FRANCHISE_REVENUE_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)
	pool, err := pgxpool.New(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	migrationRoot := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if migrationRoot == "" {
		migrationRoot = "../../migrations"
	}
	all, err := migrations.Discover(migrationRoot)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	runner, _ := migrations.NewRunner(conn.Conn())
	if err = runner.Up(ctx, all, "all"); err != nil {
		t.Fatal(err)
	}
	conn.Release()
	cfg, err := pgxpool.ParseConfig(raw)
	if err != nil {
		t.Fatal(err)
	}
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, e := c.Exec(ctx, "SET ROLE planext4u_admin_runtime")
		return e
	}
	restricted, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restricted.Close)
	now := time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC)
	s, _ := NewService(restricted, func() time.Time { return now })
	f := &revenueFixture{t: t, ctx: ctx, pool: pool, restricted: restricted, service: s, now: now, completed: now.Add(-48 * time.Hour), a: Authorization{TenantID: uuid.NewString(), Country: "IN", RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Verified multi-source accounting fixture"}, customer: uuid.NewString()}
	if err = s.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	f.apply(PublishRules, financial.Version, map[string]string{"version": financial.Version})
	return f
}

func (f *revenueFixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(f.ctx, query, args...); err != nil {
		f.t.Fatal(err)
	}
}
func (f *revenueFixture) apply(action, target string, payload any) Authorization {
	f.t.Helper()
	a := f.a
	a.ChangeID = uuid.NewString()
	raw, _ := json.Marshal(payload)
	if err := f.service.Apply(f.ctx, a, action, target, raw); err != nil {
		f.t.Fatalf("%s: %v", action, err)
	}
	return a
}
func (f *revenueFixture) rejected(action, target string, payload any) {
	f.t.Helper()
	a := f.a
	a.ChangeID = uuid.NewString()
	raw, _ := json.Marshal(payload)
	if err := f.service.Apply(f.ctx, a, action, target, raw); !errors.Is(err, ErrIncomplete) {
		f.t.Fatalf("expected incomplete %s: %v", action, err)
	}
}

func (f *revenueFixture) network() {
	master := uuid.NewString()
	codes := make([]string, 40)
	for i := range codes {
		codes[i] = fmt.Sprintf("600%03d", i+1)
	}
	f.apply(CreateCenter, master, Center{ID: master, Tier: "MASTER", Name: "Verified master", PostalCodes: codes})
	for i := 0; i < 10; i++ {
		mini := uuid.NewString()
		f.apply(CreateCenter, mini, Center{ID: mini, ParentID: master, Tier: "MINI", Name: fmt.Sprintf("Mini %d", i), PostalCodes: codes[i*4 : i*4+4]})
		for j := 0; j < 4; j++ {
			micro := uuid.NewString()
			f.apply(CreateCenter, micro, Center{ID: micro, ParentID: mini, Tier: "MICRO", Name: fmt.Sprintf("Micro %d %d", i, j), PostalCodes: codes[i*4+j : i*4+j+1]})
			if i == 0 && j == 0 {
				f.micro = micro
			}
		}
	}
	holder, licence := uuid.NewString(), uuid.NewString()
	f.exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'local',$1,$3)`, holder, f.a.TenantID, f.now)
	f.apply(GrantLicense, licence, License{ID: licence, CenterID: master, HolderID: holder, ValidFrom: f.now.Add(-30 * 24 * time.Hour), VerificationReference: "verified-source-holder"})
}

func (f *revenueFixture) payment(id, ref, method string, amount int64) {
	f.exec(`INSERT INTO payment.payments(id,tenant_id,country,customer_identity_id,order_reference,method,status,amount_minor,currency,idempotency_key,request_fingerprint,created_at,updated_at)
 VALUES($1::uuid,$2,'IN',$3,$4,$5,'CAPTURED',$6,'INR',$1::text,$7,$8,$8)`, id, f.a.TenantID, f.customer, ref, method, amount, strings.Repeat("a", 64), f.completed)
}

func (f *revenueFixture) debit(id, ref string, points int64) {
	f.exec(`INSERT INTO wallet.ledger_entries(id,tenant_id,country,customer_identity_id,entry_type,category,source_reference,delta_points,balance_after,idempotency_key,request_fingerprint,created_at)
 VALUES($1::uuid,$2,'IN',$3,'DEBIT','CHECKOUT',$4,-$5::bigint,0,$1::text,$6,$7)`, id, f.a.TenantID, f.customer, ref, points, strings.Repeat("b", 64), f.completed)
}

func (f *revenueFixture) catalog(id, paymentID string, cash, walletMinor int64) {
	snap := order.CheckoutSnapshot{CheckoutReference: "catalog-revenue-source", PaymentID: paymentID, PaymentMethod: "RAZORPAY", Total: order.Money{AmountMinor: cash, Currency: "INR"}, WalletApplied: order.Money{AmountMinor: walletMinor, Currency: "INR"}, WalletPointValueMinor: 10, Address: order.AddressSnapshot{PostalCode: "600001"}}
	raw, _ := json.Marshal(snap)
	f.exec(`INSERT INTO ordering.orders(id,tenant_id,country,customer_identity_id,revision,status,checkout_snapshot,allowed_actions,created_at,updated_at) VALUES($1,$2,'IN',$3,1,'COMPLETED',$4,'{}',$5,$5)`, id, f.a.TenantID, f.customer, raw, f.completed)
	f.exec(`INSERT INTO ordering.timeline_events(order_id,status,actor,created_at) VALUES($1,'COMPLETED','SYSTEM',$2)`, id, f.completed)
}

func (f *revenueFixture) food(id, paymentID, debitID string) {
	restaurant, cart := uuid.NewString(), uuid.NewString()
	f.exec(`INSERT INTO food.restaurants(id,tenant_id,country,owner_identity_id,name,cuisine,postal_codes,rating,verified,open,accept_until_minute,preparation_minutes,delivery_fee_minor,minimum_order_minor,currency,updated_at)
 VALUES($1,$2,'IN',$3,'Verified restaurant','{}','{600001}',0,true,true,1440,15,0,0,'INR',$4)`, restaurant, f.a.TenantID, uuid.NewString(), f.completed)
	f.exec(`INSERT INTO food.carts(id,tenant_id,country,customer_identity_id,restaurant_id,revision,postal_code,lines,subtotal_minor,delivery_fee_minor,tax_minor,total_minor,currency,pricing_version,expires_at,updated_at)
 VALUES($1,$2,'IN',$3,$4,1,'600001','[]',15000,0,0,15000,'INR','price-original',$5,$5)`, cart, f.a.TenantID, f.customer, restaurant, f.completed)
	f.exec(`INSERT INTO food.place_intents(id,tenant_id,country,customer_identity_id,cart_id,idempotency_key,request_fingerprint,authorized_terms,state,created_at,updated_at)
 VALUES($1,$2,'IN',$3,$4,'source-wallet-authorization',$5,'{"WalletPoints":1500}','COMPLETED',$6,$6)`, id, f.a.TenantID, f.customer, cart, strings.Repeat("a", 64), f.completed)
	f.exec(`INSERT INTO food.orders(id,tenant_id,country,customer_identity_id,restaurant_id,revision,status,lines,subtotal_minor,delivery_fee_minor,tax_minor,total_minor,currency,pricing_version,payment_reference,payment_status,accept_by,created_at,updated_at,source_cart_id,postal_code,payment_method,wallet_debit_entry_id,payment_expires_at)
 VALUES($1,$2,'IN',$3,$4,1,'DELIVERED','[]',15000,0,0,15000,'INR','price-original',$5,'CAPTURED',$6,$6,$6,$7,'600001','WALLET',$8,$6)`, id, f.a.TenantID, f.customer, restaurant, paymentID, f.completed, cart, debitID)
	f.exec(`INSERT INTO food.order_timeline(order_id,status,created_at) VALUES($1,'DELIVERED',$2)`, id, f.completed)
}

func (f *revenueFixture) booking(id, paymentID string, price, due int64) {
	offering, slot, provider := uuid.NewString(), uuid.NewString(), uuid.NewString()
	mode := "FULL"
	if due < price {
		mode = "ADVANCE"
	}
	f.exec(`INSERT INTO booking.offerings(id,tenant_id,country,provider_id,category_id,name,summary,duration_minutes,price_minor,advance_minor,currency,payment_mode,cancellation_policy_ref,reschedule_policy_ref,created_at,updated_at,provider_name)
 VALUES($1,$2,'IN',$3,$4,'Verified service','Verified service description',60,$5,$6,'INR',$7,'cancel-v1','reschedule-v1',$8,$8,'Verified provider')`, offering, f.a.TenantID, provider, uuid.NewString(), price, due, mode, f.completed)
	f.exec(`INSERT INTO booking.slots(id,offering_id,provider_id,starts_at,ends_at,timezone,capacity,buffer_minutes,policy_version,provider_revision) VALUES($1,$2,$3,$4,$5,'Asia/Kolkata',1,0,'policy-original',1)`, slot, offering, provider, f.completed.Add(-time.Hour), f.completed)
	f.exec(`INSERT INTO booking.bookings(id,tenant_id,country,customer_identity_id,provider_id,offering_id,slot_id,revision,status,offering_snapshot,slot_snapshot,price_minor,amount_due_minor,currency,payment_id,allowed_actions,created_at,updated_at,payment_snapshot,payment_expires_at,service_address)
 VALUES($1,$2,'IN',$3,$4,$5,$6,1,'COMPLETED',jsonb_build_object('price',jsonb_build_object('amount_minor',$7::bigint,'currency','INR'),'advance',jsonb_build_object('amount_minor',$8::bigint,'currency','INR'),'payment_mode',$11::text),'{}',$7,$8,'INR',$9,'{}',$10,$10,'{"method":"RAZORPAY"}',$10,'{"postal_code":"600001"}')`, id, f.a.TenantID, f.customer, provider, offering, slot, price, due, paymentID, f.completed, mode)
	f.exec(`INSERT INTO booking.timeline_events(booking_id,status,actor_type,created_at) VALUES($1,'COMPLETED','SYSTEM',$2)`, id, f.completed)
}

func TestPostgresFranchiseRevenueSourcesRecognizeEarnedValueAndRejectInvalidTender(t *testing.T) {
	f := newRevenueFixture(t)
	f.network()
	// The same external UUID in all three domains must remain three sources.
	id := uuid.NewString()
	catPay, foodPay, bookPay := uuid.NewString(), uuid.NewString(), uuid.NewString()
	catDebit, foodDebit := uuid.NewString(), uuid.NewString()
	f.payment(catPay, "catalog-revenue-source", "RAZORPAY", 12500)
	f.debit(catDebit, "catalog-revenue-source", 250)
	f.catalog(id, catPay, 12500, 2500)
	f.payment(foodPay, id, "WALLET", 15000)
	f.debit(foodDebit, id, 1500)
	f.food(id, foodPay, foodDebit)
	f.payment(bookPay, id, "RAZORPAY", 20000)
	f.booking(id, bookPay, 20000, 20000)
	record := func(kind string, cost int64) ProfitRecord {
		return ProfitRecord{SourceKind: kind, SourceID: id, MicroCenterID: f.micro, Costs: Costs{COGSMinor: cost}, EvidenceReference: "verified-source-accounting"}
	}
	// An absent/zero historical point conversion cannot be guessed from today's
	// policy, and does not crash the owner projection with division by zero.
	f.exec(`UPDATE ordering.orders SET checkout_snapshot=jsonb_set(checkout_snapshot,'{wallet_point_value_minor}','0') WHERE id=$1`, id)
	var missingRate bool
	if e := f.restricted.QueryRow(f.ctx, `SELECT expected_wallet_points IS NULL FROM ordering.franchise_revenue_sources WHERE id=$1`, id).Scan(&missingRate); e != nil || !missingRate {
		t.Fatalf("invalid point terms projection: %v %v", missingRate, e)
	}
	f.rejected(RecordProfit, id, record(SourceCatalog, 1000))
	f.exec(`UPDATE ordering.orders SET checkout_snapshot=jsonb_set(checkout_snapshot,'{wallet_point_value_minor}','10') WHERE id=$1`, id)
	// Same amount and country do not authorize a sibling customer's payment.
	// Construct the invalid linkage without mutating an existing payment's
	// immutable payer scope. The source validator must independently reject it.
	wrongPay := uuid.NewString()
	f.exec(`INSERT INTO payment.payments(id,tenant_id,country,customer_identity_id,order_reference,method,status,amount_minor,currency,idempotency_key,request_fingerprint,created_at,updated_at)
 SELECT $2::uuid,tenant_id,country,$3::uuid,order_reference,method,status,amount_minor,currency,$2::text,request_fingerprint,created_at,updated_at FROM payment.payments WHERE id=$1`, catPay, wrongPay, uuid.NewString())
	f.exec(`UPDATE ordering.orders SET checkout_snapshot=jsonb_set(checkout_snapshot,'{payment_id}',to_jsonb($2::text)) WHERE id=$1`, id, wrongPay)
	f.rejected(RecordProfit, id, record(SourceCatalog, 1000))
	f.exec(`UPDATE ordering.orders SET checkout_snapshot=jsonb_set(checkout_snapshot,'{payment_id}',to_jsonb($2::text)) WHERE id=$1`, id, catPay)
	f.exec(`UPDATE payment.payments SET order_reference='wrong-source-reference' WHERE id=$1`, catPay)
	f.rejected(RecordProfit, id, record(SourceCatalog, 1000))
	f.exec(`UPDATE payment.payments SET order_reference='catalog-revenue-source' WHERE id=$1`, catPay)
	for i, kind := range []string{SourceCatalog, SourceFood, SourceBooking} {
		f.apply(RecordProfit, id, record(kind, int64(i+1)*1000))
	}
	f.apply(AmendProfit, id, CostAmendment{ProfitRecord: record(SourceFood, 2500), ExpectedRevision: 1})
	// A pre-source-kind writer cannot mutate non-catalog records through its
	// old UUID-only UPDATE predicate during a rolling paired deployment.
	if _, e := f.restricted.Exec(f.ctx, `UPDATE fulfillment.franchise_costs SET costs='{"cogs_minor":999}' WHERE tenant_id=$1 AND country='IN' AND order_id=$2 AND revision=1`, f.a.TenantID, id); e == nil {
		t.Fatal("stale catalog writer changed another source kind")
	}
	var catalogCost int64
	if e := f.pool.QueryRow(f.ctx, `SELECT (costs->>'cogs_minor')::bigint FROM fulfillment.franchise_costs WHERE tenant_id=$1 AND source_kind='CATALOG' AND order_id=$2`, f.a.TenantID, id).Scan(&catalogCost); e != nil || catalogCost != 1000 {
		t.Fatalf("stale mixed-kind update did not roll back: %d %v", catalogCost, e)
	}
	w, err := f.service.Workspace(f.ctx, f.a.TenantID, "IN")
	if err != nil {
		t.Fatal(err)
	}
	if len(w.Costs) != 3 {
		t.Fatalf("cross-domain collision lost a cost record: %+v", w.Costs)
	}
	for _, c := range w.Costs {
		want := int64(15000)
		if c.SourceKind == SourceBooking {
			want = 20000
		}
		if c.RevenueMinor != want || c.SourceID != id || (c.OrderID != "") != (c.SourceKind == SourceCatalog) {
			t.Fatalf("wrong earned revenue or alias: %+v", c)
		}
	}
	period := Period{StartsAt: f.now.Add(-72 * time.Hour), EndsAt: f.now.Add(-24 * time.Hour), PolicyVersion: financial.Version}
	batch := uuid.NewString()
	auth := f.apply(PostDistribution, batch, period)
	raw, _ := json.Marshal(period)
	if err = f.service.Apply(f.ctx, auth, PostDistribution, batch, raw); err != nil {
		t.Fatal("close replay", err)
	}
	w, err = f.service.Workspace(f.ctx, f.a.TenantID, "IN")
	if err != nil {
		t.Fatal(err)
	}
	st := w.Statements[0]
	if st.SourceCount != 3 || st.SourceOrderCount != 1 || st.NetProfitMinor != 43500 || len(st.SourceReferences) != 0 || len(st.SourceOrderIDs) != 0 || st.RequiresReconciliation {
		t.Fatalf("wrong consolidated statement: %+v", st)
	}
	var sourceCount, claimCount int
	if err = f.pool.QueryRow(f.ctx, `SELECT jsonb_array_length(snapshot->'source_references'),(SELECT count(*) FROM fulfillment.franchise_source_claims WHERE batch_id=$1) FROM fulfillment.franchise_batches WHERE id=$1`, batch).Scan(&sourceCount, &claimCount); err != nil || sourceCount != 3 || claimCount != 3 {
		t.Fatalf("non-durable source references: %d %d %v", sourceCount, claimCount, err)
	}
	check := func(want bool) {
		t.Helper()
		tx, e := f.restricted.Begin(f.ctx)
		if e != nil {
			t.Fatal(e)
		}
		defer tx.Rollback(f.ctx)
		e = ValidatePayableBatch(f.ctx, tx, f.a.TenantID, "IN", batch)
		if (e == nil) != want {
			t.Fatalf("payout source authority valid=%v: %v", want, e)
		}
	}
	check(true)
	// Imported or corrupt positive ledger credits cannot be funded by an empty
	// statement merely because an empty set of source checks is vacuously true.
	emptyBatch := uuid.NewString()
	emptySnapshot, _ := json.Marshal(Statement{ID: emptyBatch, State: "POSTED", Currency: "INR", SourceOrderIDs: []string{}, SourceReferences: []SourceReference{}, Pools: []CenterPool{}})
	f.exec(`INSERT INTO fulfillment.franchise_batches(id,tenant_id,country,starts_at,ends_at,policy_version,currency,state,snapshot,created_at)
 VALUES($1,$2,'IN',$3,$4,$5,'INR','POSTED',$6,$4)`, emptyBatch, f.a.TenantID, f.now.Add(-time.Hour), f.now, financial.Version, emptySnapshot)
	f.exec(`INSERT INTO fulfillment.franchise_profit_entries(id,tenant_id,country,batch_id,center_id,holder_id,amount_minor,currency,kind,created_at)
 VALUES($1,$2,'IN',$3,$4,$5,1000,'INR','ACCRUAL',$6)`, uuid.NewString(), f.a.TenantID, emptyBatch, f.micro, uuid.NewString(), f.now)
	tx, err := f.restricted.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	err = ValidatePayableBatch(f.ctx, tx, f.a.TenantID, "IN", emptyBatch)
	_ = tx.Rollback(f.ctx)
	if !errors.Is(err, ErrIncomplete) {
		t.Fatalf("unbacked positive credit became payable: %v", err)
	}
	// A one-point reversal is enough to invalidate the original wallet tender.
	f.exec(`INSERT INTO wallet.ledger_entries(id,tenant_id,country,customer_identity_id,entry_type,category,source_reference,reverses_entry_id,delta_points,balance_after,idempotency_key,request_fingerprint,created_at)
 VALUES($1,$2,'IN',$3,'REVERSAL','REFUND',$4,$5,1,1,'partial-source-refund',$6,$7)`, uuid.NewString(), f.a.TenantID, f.customer, id, foodDebit, strings.Repeat("c", 64), f.now)
	check(false)
	w, err = f.service.Workspace(f.ctx, f.a.TenantID, "IN")
	if err != nil {
		t.Fatal(err)
	}
	flagged := false
	for _, statement := range w.Statements {
		if statement.ID == batch {
			flagged = statement.RequiresReconciliation
		}
	}
	if !flagged {
		t.Fatal("late tender reversal not flagged for original source batch")
	}
	wrong := f.a
	wrong.Country = "NG"
	wrong.ChangeID = uuid.NewString()
	encoded, _ := json.Marshal(record(SourceFood, 0))
	if e := f.service.Apply(f.ctx, wrong, RecordProfit, id, encoded); !errors.Is(e, ErrIncomplete) {
		t.Fatalf("cross-country source accepted: %v", e)
	}
	// Independently completed advance bookings remain visible but cannot close on
	// a deposit alone; the dedicated final-balance workflow supplies the remainder.
	other := *f
	other.a.TenantID = uuid.NewString()
	other.customer = uuid.NewString()
	other.apply(PublishRules, financial.Version, map[string]string{"version": financial.Version})
	advanceID, advancePay := uuid.NewString(), uuid.NewString()
	other.payment(advancePay, advanceID, "RAZORPAY", 5000)
	other.booking(advanceID, advancePay, 20000, 5000)
	other.rejected(RecordProfit, advanceID, ProfitRecord{SourceKind: SourceBooking, SourceID: advanceID, MicroCenterID: f.micro, EvidenceReference: "verified-advance-booking"})
	other.rejected(PostDistribution, uuid.NewString(), period)
	// A separate durable balance intent and independently settled provider receipt
	// fund the remaining value. Neither a captured deposit nor a SETTLED flag alone
	// can make the source payable.
	balanceID, balancePay := uuid.NewString(), uuid.NewString()
	other.exec(`INSERT INTO booking.final_balance_intents(id,tenant_id,country,customer_identity_id,booking_id,idempotency_key,fingerprint,authorized_revision,original_payment_id,original_payment_method,price_minor,advance_minor,amount_minor,currency,payment_method,state,payment_id,expires_at,created_at,updated_at)
 VALUES($1,$2,'IN',$3,$4,'verified-balance-fixture',$5,1,$6,'RAZORPAY',20000,5000,15000,'INR','RAZORPAY','SETTLED',$7,$8,$8,$8)`, balanceID, other.a.TenantID, other.customer, advanceID, strings.Repeat("d", 64), advancePay, balancePay, other.completed)
	other.rejected(PostDistribution, uuid.NewString(), period)
	other.payment(balancePay, "booking-balance-"+balanceID, "RAZORPAY", 15000)
	other.exec(`UPDATE payment.payments SET order_reference='unrelated-final-receipt' WHERE id=$1`, balancePay)
	other.rejected(PostDistribution, uuid.NewString(), period)
	other.exec(`UPDATE payment.payments SET order_reference=$2 WHERE id=$1`, balancePay, "booking-balance-"+balanceID)
	other.exec(`UPDATE booking.final_balance_intents SET original_payment_id=$2 WHERE id=$1`, balanceID, uuid.NewString())
	other.rejected(RecordProfit, advanceID, ProfitRecord{SourceKind: SourceBooking, SourceID: advanceID, MicroCenterID: f.micro, EvidenceReference: "mismatched-balance-original"})
	other.exec(`UPDATE booking.final_balance_intents SET original_payment_id=$2 WHERE id=$1`, balanceID, advancePay)
	other.network()
	other.apply(RecordProfit, advanceID, ProfitRecord{SourceKind: SourceBooking, SourceID: advanceID, MicroCenterID: other.micro, EvidenceReference: "verified-final-booking-accounting"})
	finalBatch := uuid.NewString()
	other.apply(PostDistribution, finalBatch, period)
	finalView, e := other.service.Workspace(other.ctx, other.a.TenantID, "IN")
	if e != nil || len(finalView.Statements) != 1 || finalView.Statements[0].NetProfitMinor != 20000 || finalView.Statements[0].SourceCount != 1 || finalView.Statements[0].SourceOrderCount != 0 || finalView.Statements[0].RequiresReconciliation {
		t.Fatalf("booking final receipt did not fund exactly full price: %+v %v", finalView, e)
	}
	other.exec(`UPDATE payment.payments SET status='REFUND_REQUESTED' WHERE id=$1`, balancePay)
	finalView, e = other.service.Workspace(other.ctx, other.a.TenantID, "IN")
	if e != nil || !finalView.Statements[0].RequiresReconciliation {
		t.Fatalf("final balance refund not flagged: %+v %v", finalView, e)
	}
	// A receipt can fund only one completed source, even when two domains happen
	// to use the same external UUID and therefore the same legacy payment ref.
	reuse := *f
	reuse.a.TenantID = uuid.NewString()
	reuse.customer = uuid.NewString()
	reusedID, reusedPay := uuid.NewString(), uuid.NewString()
	reuse.payment(reusedPay, reusedID, "RAZORPAY", 15000)
	reuse.food(reusedID, reusedPay, uuid.NewString())
	reuse.booking(reusedID, reusedPay, 15000, 15000)
	reuse.exec(`UPDATE food.orders SET payment_method='RAZORPAY',wallet_debit_entry_id=NULL WHERE id=$1`, reusedID)
	for _, kind := range []string{SourceFood, SourceBooking} {
		reuse.rejected(RecordProfit, reusedID, ProfitRecord{SourceKind: kind, SourceID: reusedID, MicroCenterID: f.micro, EvidenceReference: "reused-provider-capture"})
	}
	// Distinct payment invoices still cannot reuse one original wallet debit.
	secondPay, sharedDebit := uuid.NewString(), uuid.NewString()
	reuse.exec(`UPDATE payment.payments SET method='WALLET' WHERE id=$1`, reusedPay)
	reuse.payment(secondPay, reusedID, "WALLET", 15000)
	reuse.debit(sharedDebit, reusedID, 1500)
	reuse.exec(`UPDATE food.orders SET payment_method='WALLET',wallet_debit_entry_id=$2 WHERE id=$1`, reusedID, sharedDebit)
	reuse.exec(`UPDATE booking.bookings SET payment_id=$2,wallet_debit_entry_id=$3,payment_snapshot='{"method":"WALLET"}' WHERE id=$1`, reusedID, secondPay, sharedDebit)
	holdID := uuid.NewString()
	reuse.exec(`INSERT INTO booking.slot_holds(id,tenant_id,country,customer_identity_id,slot_id,status,expires_at,created_at)
 SELECT $2,tenant_id,country,customer_identity_id,slot_id,'CONSUMED',created_at,created_at FROM booking.bookings WHERE id=$1`, reusedID, holdID)
	reuse.exec(`INSERT INTO booking.creation_intents(id,tenant_id,country,customer_identity_id,idempotency_key,request_fingerprint,hold_id,slot_id,authorized_terms,state,created_at,updated_at)
 SELECT id,tenant_id,country,customer_identity_id,'original-wallet-booking-terms',$3,$2,slot_id,jsonb_build_object('ID',id::text,'Scope',jsonb_build_object('TenantID',tenant_id::text,'Country',country,'CustomerID',customer_identity_id::text),'Offering',offering_snapshot,'Amount',jsonb_build_object('amount_minor',amount_due_minor,'currency',currency),'Request',jsonb_build_object('payment_method','WALLET'),'Policy',jsonb_build_object('WalletPointValueMinor',10)),'COMPLETED',created_at,created_at FROM booking.bookings WHERE id=$1`, reusedID, holdID, strings.Repeat("f", 64))
	reuse.exec(`UPDATE booking.creation_intents i SET progress=jsonb_build_object('PaymentID',b.payment_id::text,'WalletDebitID',b.wallet_debit_entry_id::text) FROM booking.bookings b WHERE i.id=b.id AND b.id=$1`, reusedID)
	for _, kind := range []string{SourceFood, SourceBooking} {
		reuse.rejected(RecordProfit, reusedID, ProfitRecord{SourceKind: kind, SourceID: reusedID, MicroCenterID: f.micro, EvidenceReference: "reused-wallet-debit"})
	}
	// Explicit distinct debit receipts make both sources valid; sharing a legacy
	// UUID/reference alone must not collapse the two real purchases.
	secondDebit := uuid.NewString()
	reuse.debit(secondDebit, reusedID, 1500)
	reuse.exec(`UPDATE booking.bookings SET wallet_debit_entry_id=$2 WHERE id=$1`, reusedID, secondDebit)
	reuse.apply(PublishRules, financial.Version, map[string]string{"version": financial.Version})
	reuse.network()
	for _, kind := range []string{SourceFood, SourceBooking} {
		reuse.apply(RecordProfit, reusedID, ProfitRecord{SourceKind: kind, SourceID: reusedID, MicroCenterID: reuse.micro, EvidenceReference: "separate-wallet-purchases"})
	}
	reuseBatch := uuid.NewString()
	reuse.apply(PostDistribution, reuseBatch, period)
	reuseView, e := reuse.service.Workspace(reuse.ctx, reuse.a.TenantID, "IN")
	if e != nil || len(reuseView.Statements) != 1 || reuseView.Statements[0].NetProfitMinor != 30000 || reuseView.Statements[0].SourceCount != 2 || reuseView.Statements[0].RequiresReconciliation {
		t.Fatalf("distinct source tenders did not remain distinct: %v", e)
	}
}

func TestPostgresFranchiseBookingPurchasedTermsFailClosed(t *testing.T) {
	f := newRevenueFixture(t)
	f.network()
	id, paymentID := uuid.NewString(), uuid.NewString()
	f.payment(paymentID, id, "RAZORPAY", 20000)
	f.booking(id, paymentID, 20000, 20000)
	record := ProfitRecord{SourceKind: SourceBooking, SourceID: id, MicroCenterID: f.micro, EvidenceReference: "original-purchased-service"}
	changes := []string{
		`price_minor=25000,amount_due_minor=25000`,
		`currency='NGN'`,
		`amount_due_minor=19000`,
		`offering_snapshot='{}'`,
		`offering_snapshot=jsonb_set(offering_snapshot,'{advance,amount_minor}','"invalid"')`,
	}
	var original []byte
	if err := f.pool.QueryRow(f.ctx, `SELECT offering_snapshot FROM booking.bookings WHERE id=$1`, id).Scan(&original); err != nil {
		t.Fatal(err)
	}
	for _, change := range changes {
		f.exec(`UPDATE booking.bookings SET `+change+` WHERE id=$1`, id)
		var count int
		var invalid bool
		if err := f.restricted.QueryRow(f.ctx, `SELECT count(*),bool_and(revenue_minor IS NULL) FROM booking.franchise_revenue_sources WHERE id=$1`, id).Scan(&count, &invalid); err != nil || count != 1 || !invalid {
			t.Fatalf("invalid source vanished or became earned: %d %t %v", count, invalid, err)
		}
		f.rejected(RecordProfit, id, record)
		f.exec(`UPDATE booking.bookings SET price_minor=20000,amount_due_minor=20000,currency='INR',offering_snapshot=$2 WHERE id=$1`, id, original)
	}
	f.apply(RecordProfit, id, record)
	period := Period{StartsAt: f.completed.Add(-time.Hour), EndsAt: f.completed.Add(time.Hour), PolicyVersion: financial.Version}
	batch := uuid.NewString()
	f.apply(PostDistribution, batch, period)
	f.exec(`UPDATE booking.bookings SET price_minor=25000,amount_due_minor=25000 WHERE id=$1`, id)
	f.exec(`UPDATE payment.payments SET amount_minor=25000 WHERE id=$1`, paymentID)
	view, err := f.service.Workspace(f.ctx, f.a.TenantID, "IN")
	if err != nil || len(view.Statements) != 1 || !view.Statements[0].RequiresReconciliation {
		t.Fatalf("changed completed purchase escaped reconciliation: %+v %v", view, err)
	}
	tx, err := f.restricted.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(f.ctx)
	if err = ValidatePayableBatch(f.ctx, tx, f.a.TenantID, "IN", batch); !errors.Is(err, ErrIncomplete) {
		t.Fatal("corrupt purchase remained payable", err)
	}
}
