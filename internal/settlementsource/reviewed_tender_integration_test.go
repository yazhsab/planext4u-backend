//go:build integration

package settlementsource_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/franchise"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/purchasetender"
	"github.com/yazhsab/planext4u-backend/internal/settlementsource"
	"github.com/yazhsab/planext4u-backend/internal/supplierterms"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
	"github.com/yazhsab/planext4u-backend/internal/walletcash"
)

type reviewedSourceProvider struct{}

func (reviewedSourceProvider) Initialize(_ context.Context, v payment.ProviderInitialization) (payment.ProviderSession, error) {
	ref := "order_" + strings.ReplaceAll(v.PaymentID, "-", "")
	return payment.ProviderSession{ProviderReference: ref, ClientHandoff: payment.ClientHandoff{Type: "RAZORPAY_CHECKOUT", PublicKey: "rzp_test_source_boundary", ProviderOrderID: ref}}, nil
}
func (reviewedSourceProvider) Refund(_ context.Context, v payment.ProviderRefundRequest) (payment.ProviderRefundSubmission, error) {
	return payment.ProviderRefundSubmission{ProviderRefundReference: "refund_" + strings.ReplaceAll(v.PaymentID, "-", ""), Status: payment.StatusRefundSubmitted}, nil
}

type reviewedSourceFixture struct {
	t                        *testing.T
	ctx                      context.Context
	pool                     *pgxpool.Pool
	now                      time.Time
	tenant, customer, vendor string
	secret                   []byte
	payments                 *payment.PostgresService
	points                   *wallet.PostgresService
	cash                     *walletcash.Service
	policy                   *supplierterms.Service
	sequence                 int
}

type reviewedSource struct {
	id, kind        string
	price, due      int64
	terms, progress []byte
	payment         payment.Payment
	cashEntry       *walletcash.Entry
	pointEntry      *wallet.LedgerEntry
	entry           settlementsource.Entry
}

func (f *reviewedSourceFixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(f.ctx, sql, args...); err != nil {
		f.t.Fatal(err)
	}
}
func (f *reviewedSourceFixture) scope() walletcash.Scope {
	return walletcash.Scope{TenantID: f.tenant, Country: "IN", CustomerID: f.customer}
}
func (f *reviewedSourceFixture) payScope() payment.Scope {
	return payment.Scope{TenantID: f.tenant, Country: "IN", CustomerID: f.customer}
}
func (f *reviewedSourceFixture) capture(p payment.Payment) payment.Payment {
	f.t.Helper()
	if p.Method == payment.MethodWallet {
		return p
	}
	raw, _ := json.Marshal(payment.ProviderEvent{EventID: "source-captured-" + uuid.NewString(), PaymentID: p.ID, ProviderReference: p.ProviderReference, ProviderTransactionReference: "pay_" + strings.ReplaceAll(p.ID, "-", ""), Status: payment.StatusCaptured, AmountMinor: p.Amount.AmountMinor, Currency: p.Amount.Currency})
	v, _, err := f.payments.HandleWebhook(p.Method, payment.Sign(f.secret, raw), raw)
	if err != nil {
		f.t.Fatal(err)
	}
	return v
}

// This fixture constructs immutable completed owner facts to exercise the
// independent source boundary, not to claim the booking/food UI lifecycle.
// All monetary funding, point debits, cash debits and provider captures are real
// service operations under their restricted runtime roles in a disposable DB.
func (f *reviewedSourceFixture) source(kind string, price, due, points, cashMinor int64) *reviewedSource {
	f.t.Helper()
	id := uuid.NewString()
	expires := f.now.Add(time.Hour)
	tx, err := f.pool.Begin(f.ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	supplier, err := f.policy.AuthorizeInTransaction(f.ctx, tx, supplierterms.Request{TenantID: f.tenant, Country: "IN", CustomerID: f.customer, SourceKind: kind, SourceID: id, PayeeID: f.vendor, Currency: "INR", GrossMinor: price})
	if err != nil {
		tx.Rollback(f.ctx)
		f.t.Fatal(err)
	}
	if err = tx.Commit(f.ctx); err != nil {
		f.t.Fatal(err)
	}
	basis := due
	if kind == "FOOD" {
		basis = price
	}
	method := purchasetender.ExternalMethod("INR", due, points, 100, cashMinor)
	plan, err := purchasetender.New(purchasetender.Input{Gross: payment.Money{AmountMinor: due, Currency: "INR"}, CapBasisMinor: basis, VendorTier: supplier.Tier, WalletPoints: points, PointValueMinor: 100, WalletRedemptionBasisPoints: supplier.WalletRedemptionBasisPoints, CashWalletMinor: cashMinor, Method: method})
	if err != nil {
		f.t.Fatal(err)
	}
	p, _, err := f.payments.CreateWithPayerBefore(f.ctx, f.payScope(), "original-reviewed-source-"+id, id, method, plan.ExternalDue, payment.Payer{Name: "Synthetic source customer"}, expires)
	if err != nil {
		f.t.Fatal(err)
	}
	p = f.capture(p)
	s := &reviewedSource{id: id, kind: kind, price: price, due: due, payment: p}
	progress := map[string]any{"PaymentID": p.ID}
	if points > 0 {
		e, _, err := f.points.RedeemBefore(f.ctx, wallet.Scope{TenantID: f.tenant, Country: "IN", CustomerID: f.customer}, "source-points-"+id, id, points, expires)
		if err != nil {
			f.t.Fatal(err)
		}
		s.pointEntry = &e
		progress["WalletDebitID"] = e.ID
	}
	if cashMinor > 0 {
		r, _, err := f.cash.ReserveBefore(f.ctx, f.scope(), "source-reserve-"+id, walletcash.Source{Kind: kind, ID: id}, plan.CashWalletApplied, expires)
		if err != nil {
			f.t.Fatal(err)
		}
		e, _, err := f.cash.CommitBefore(f.ctx, f.scope(), "source-debit-"+id, r.ID, expires)
		if err != nil {
			f.t.Fatal(err)
		}
		s.cashEntry = &e
		progress["Cash"] = purchasetender.CashProgress{ReservationID: r.ID, DebitID: e.ID}
	}
	var debit any
	if s.pointEntry != nil {
		debit = s.pointEntry.ID
	}
	terms := map[string]any{"ID": id, "Tender": plan, "Supplier": supplier, "ExpiresAt": expires}
	s.progress, _ = json.Marshal(progress)
	if kind == "BOOKING" {
		offering, slot, hold := uuid.NewString(), uuid.NewString(), uuid.NewString()
		mode := "FULL"
		if due < price {
			mode = "ADVANCE"
		}
		o := map[string]any{"id": offering, "provider_id": f.vendor, "price": payment.Money{AmountMinor: price, Currency: "INR"}, "advance": payment.Money{AmountMinor: due, Currency: "INR"}, "payment_mode": mode}
		offeringJSON, _ := json.Marshal(o)
		terms["Scope"] = map[string]any{"TenantID": f.tenant, "Country": "IN", "CustomerID": f.customer}
		terms["Offering"] = o
		terms["Slot"] = map[string]any{"id": slot}
		terms["Amount"] = plan.Gross
		terms["Policy"] = map[string]any{"WalletPointValueMinor": 100}
		terms["Request"] = map[string]any{"hold_id": hold, "payment_method": method, "wallet_points": points, "cash_wallet_minor": cashMinor}
		s.terms, _ = json.Marshal(terms)
		f.sequence++
		f.exec(`INSERT INTO booking.offerings(id,tenant_id,country,provider_id,category_id,name,summary,duration_minutes,price_minor,advance_minor,currency,payment_mode,cancellation_policy_ref,reschedule_policy_ref,created_at,updated_at,provider_name) VALUES($1,$2,'IN',$3,$4,'Synthetic purchased service','Original service authority',60,$5,$6,'INR',$7,'cancel','reschedule',$8,$8,'Synthetic vendor')`, offering, f.tenant, f.vendor, uuid.NewString(), price, due, mode, f.now)
		start := f.now.Add(time.Duration(f.sequence) * time.Hour)
		f.exec(`INSERT INTO booking.slots(id,offering_id,provider_id,starts_at,ends_at,timezone,capacity,buffer_minutes,policy_version,provider_revision) VALUES($1,$2,$3,$4,$5,'Asia/Kolkata',1,0,'original',1)`, slot, offering, f.vendor, start, start.Add(time.Hour))
		f.exec(`INSERT INTO booking.slot_holds(id,tenant_id,country,customer_identity_id,slot_id,status,expires_at,created_at) VALUES($1,$2,'IN',$3,$4,'CONSUMED',$5,$6)`, hold, f.tenant, f.customer, slot, expires, f.now)
		f.exec(`INSERT INTO booking.creation_intents(id,tenant_id,country,customer_identity_id,idempotency_key,request_fingerprint,hold_id,slot_id,authorized_terms,progress,state,created_at,updated_at) VALUES($1::uuid,$2,'IN',$3,$1::text,$4,$5,$6,$7,$8,'COMPLETED',$9,$9)`, id, f.tenant, f.customer, strings.Repeat("a", 64), hold, slot, s.terms, s.progress, f.now)
		paymentJSON, _ := json.Marshal(p)
		f.exec(`INSERT INTO booking.bookings(id,tenant_id,country,customer_identity_id,provider_id,offering_id,slot_id,revision,status,offering_snapshot,slot_snapshot,price_minor,amount_due_minor,currency,payment_id,wallet_debit_entry_id,allowed_actions,created_at,updated_at,payment_snapshot,payment_expires_at,service_address) VALUES($1,$2,'IN',$3,$4,$5,$6,1,'COMPLETED',$7,'{}',$8,$9,'INR',$10,$11,'{}',$12,$12,$13,$14,'{"postal_code":"600001"}')`, id, f.tenant, f.customer, f.vendor, offering, slot, offeringJSON, price, due, p.ID, debit, f.now, paymentJSON, expires)
		f.exec(`INSERT INTO booking.timeline_events(booking_id,status,actor_type,created_at) VALUES($1,'COMPLETED','SYSTEM',$2)`, id, f.now)
	} else {
		restaurant, cart := uuid.NewString(), uuid.NewString()
		subtotal := payment.Money{AmountMinor: price, Currency: "INR"}
		delivery := payment.Money{AmountMinor: 2000, Currency: "INR"}
		tax := payment.Money{AmountMinor: due - price - 2000, Currency: "INR"}
		c := map[string]any{"id": cart, "restaurant": map[string]any{"id": restaurant}, "lines": []any{}, "subtotal": subtotal, "delivery_fee": delivery, "tax": tax, "total": plan.Gross, "pricing_version": "source-original-v1"}
		terms["TenantID"], terms["Country"], terms["CustomerID"] = f.tenant, "IN", f.customer
		terms["Cart"], terms["Method"], terms["WalletPoints"] = c, method, points
		s.terms, _ = json.Marshal(terms)
		f.exec(`INSERT INTO food.restaurants(id,tenant_id,country,owner_identity_id,name,cuisine,postal_codes,rating,verified,open,accept_until_minute,preparation_minutes,delivery_fee_minor,minimum_order_minor,currency,updated_at) VALUES($1,$2,'IN',$3,'Synthetic original kitchen','{}','{600001}',0,true,true,1440,15,2000,0,'INR',$4)`, restaurant, f.tenant, f.vendor, f.now)
		f.exec(`INSERT INTO food.carts(id,tenant_id,country,customer_identity_id,restaurant_id,revision,postal_code,lines,subtotal_minor,delivery_fee_minor,tax_minor,total_minor,currency,pricing_version,expires_at,updated_at) VALUES($1,$2,'IN',$3,$4,1,'600001','[]',$5,2000,$6,$7,'INR','source-original-v1',$8,$9)`, cart, f.tenant, f.customer, restaurant, price, tax.AmountMinor, due, expires, f.now)
		f.exec(`INSERT INTO food.place_intents(id,tenant_id,country,customer_identity_id,cart_id,idempotency_key,request_fingerprint,authorized_terms,progress,state,created_at,updated_at) VALUES($1::uuid,$2,'IN',$3,$4,$1::text,$5,$6,$7,'COMPLETED',$8,$8)`, id, f.tenant, f.customer, cart, strings.Repeat("b", 64), s.terms, s.progress, f.now)
		f.exec(`INSERT INTO food.orders(id,tenant_id,country,customer_identity_id,restaurant_id,revision,status,lines,subtotal_minor,delivery_fee_minor,tax_minor,total_minor,currency,pricing_version,payment_reference,payment_status,accept_by,created_at,updated_at,source_cart_id,postal_code,payment_method,wallet_debit_entry_id,payment_expires_at) VALUES($1,$2,'IN',$3,$4,1,'DELIVERED','[]',$5,2000,$6,$7,'INR','source-original-v1',$8,'CAPTURED',$9,$9,$9,$10,'600001',$11,$12,$13)`, id, f.tenant, f.customer, restaurant, price, tax.AmountMinor, due, p.ID, f.now, cart, method, debit, expires)
		f.exec(`INSERT INTO food.order_timeline(order_id,status,created_at) VALUES($1,'DELIVERED',$2)`, id, f.now)
	}
	return s
}

func (f *reviewedSourceFixture) assertSource(s *reviewedSource, eligible bool) {
	f.t.Helper()
	for _, role := range []string{"planext4u_admin_runtime", "planext4u_fulfillment_runtime"} {
		tx, err := f.pool.Begin(f.ctx)
		if err != nil {
			f.t.Fatal(err)
		}
		if _, err = tx.Exec(f.ctx, "SET LOCAL ROLE "+role); err != nil {
			tx.Rollback(f.ctx)
			f.t.Fatal(err)
		}
		fact, err := franchise.ValidateEarnedSource(f.ctx, tx, f.tenant, "IN", s.kind, s.id)
		tx.Rollback(f.ctx)
		want := s.price
		if s.kind == "FOOD" {
			want = s.due
		}
		if eligible && (err != nil || fact.RevenueMinor != want) {
			f.t.Fatal("original gross was not conserved", role, fact, err)
		}
		if !eligible && !errors.Is(err, franchise.ErrIncomplete) {
			f.t.Fatal("invalid source hidden or raised dependency error", role, err)
		}
	}
	tx, err := f.pool.Begin(f.ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	defer tx.Rollback(f.ctx)
	if _, err = tx.Exec(f.ctx, `SET LOCAL ROLE planext4u_fulfillment_runtime`); err != nil {
		f.t.Fatal(err)
	}
	entry, err := settlementsource.LoadSupplierPayable(f.ctx, tx, settlementsource.Scope{TenantID: f.tenant, Country: "IN", AccountID: f.vendor, ApplicationRole: "VENDOR"}, s.kind, s.id)
	if eligible && (err != nil || entry.GrossMinor != s.price || entry.NetMinor != s.price-s.price/10) {
		f.t.Fatal("supplier payable confused deposit, fee or funding", entry, err)
	}
	if !eligible && !errors.Is(err, settlementsource.ErrIneligible) {
		f.t.Fatal("unsupported source remained payable or hid DB outage", entry, err)
	}
}

func TestPostgresReviewedSupplierTenderSourcesConserveGrossAndRejectReturnedFunding(t *testing.T) {
	ctx, pool := integrationfixture.Database(t, "REVIEWED_SUPPLIER_SOURCE_DATABASE_TEST_URL")
	f := &reviewedSourceFixture{t: t, ctx: ctx, pool: pool, now: time.Now().UTC().Truncate(time.Microsecond), tenant: uuid.NewString(), customer: uuid.NewString(), vendor: uuid.NewString(), secret: []byte(strings.Repeat("synthetic-reviewed-source-secret", 2))}
	f.payments, _ = payment.NewPostgresService(integrationfixture.RuntimePool(t, ctx, pool, "planext4u_payment_runtime"), func() time.Time { return f.now }, map[payment.Method][]byte{payment.MethodRazorpay: f.secret}, map[payment.Method]payment.ProviderInitializer{payment.MethodRazorpay: reviewedSourceProvider{}})
	f.points, _ = wallet.NewPostgresService(integrationfixture.RuntimePool(t, ctx, pool, "planext4u_wallet_runtime"), func() time.Time { return f.now }, wallet.RewardPolicy{}, wallet.Program{})
	f.cash = integrationfixture.CashWallet(t, ctx, pool, f.payments, func() time.Time { return f.now })
	policy, auth, input := integrationfixture.SupplierAuthority(t, ctx, pool, func() time.Time { return f.now }, f.tenant, f.customer, f.vendor, "BOOKING")
	f.policy = policy
	rate := int64(4000)
	input.ExpectedRevision, input.Version, input.TierRates[0].WalletRedemptionBasisPoints = 1, "reviewed-booking-original", &rate
	auth.ChangeID = uuid.NewString()
	integrationfixture.PublishSupplier(t, ctx, policy, auth, input)
	input.SourceKind, input.GrossBasis, input.ExpectedRevision, input.Version = "FOOD", "ITEM_SUBTOTAL", 0, "reviewed-food-original"
	auth.ChangeID = uuid.NewString()
	integrationfixture.PublishSupplier(t, ctx, policy, auth, input)
	integrationfixture.FundCash(t, ctx, f.cash, f.scope(), 200000, f.capture)
	if _, _, err := f.points.Credit(wallet.Scope{TenantID: f.tenant, Country: "IN", CustomerID: f.customer}, "synthetic-original-source-points", "ACCEPTANCE_POINTS", "original-point-lot", 10000, f.now.AddDate(1, 0, 0)); err != nil {
		t.Fatal(err)
	}
	var first *reviewedSource
	for _, tc := range []struct {
		name, kind               string
		price, due, points, cash int64
	}{
		{"booking-full-mixed", "BOOKING", 10000, 10000, 10, 4000},
		{"booking-advance-mixed", "BOOKING", 50000, 10000, 10, 4000},
		{"booking-advance-zero-external", "BOOKING", 50000, 10000, 0, 10000},
		{"food-mixed", "FOOD", 24000, 27200, 80, 10000},
		{"food-zero-external", "FOOD", 24000, 27200, 0, 27200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.t = t
			s := f.source(tc.kind, tc.price, tc.due, tc.points, tc.cash)
			if first == nil {
				first = s
			}
			var finalPayment *payment.Payment
			if tc.due < tc.price {
				f.assertSource(s, false)
				balanceID := uuid.NewString()
				remaining := payment.Money{AmountMinor: tc.price - tc.due, Currency: "INR"}
				expires := f.now.Add(time.Hour)
				p, _, err := f.payments.CreateWithPayerBefore(ctx, f.payScope(), "source-final-balance-"+balanceID, "booking-balance-"+balanceID, payment.MethodRazorpay, remaining, payment.Payer{Name: "Synthetic customer final consent"}, expires)
				if err != nil {
					t.Fatal(err)
				}
				f.exec(`INSERT INTO booking.final_balance_intents(id,tenant_id,country,customer_identity_id,booking_id,idempotency_key,fingerprint,authorized_revision,original_payment_id,original_payment_method,price_minor,advance_minor,amount_minor,currency,payment_method,state,payment_id,expires_at,created_at,updated_at) VALUES($1::uuid,$2,'IN',$3,$4,$1::text,$5,1,$6,$7,$8,$9,$10,'INR','RAZORPAY','SETTLED',$11,$12,$13,$13)`, balanceID, f.tenant, f.customer, s.id, strings.Repeat("c", 64), s.payment.ID, s.payment.Method, s.price, s.due, remaining.AmountMinor, p.ID, expires, f.now)
				f.assertSource(s, false) // A SETTLED flag cannot replace a captured receipt.
				captured := f.capture(p)
				finalPayment = &captured
				f.assertSource(s, true)
				f.exec(`UPDATE booking.final_balance_intents SET original_payment_id=$2 WHERE id=$1`, balanceID, uuid.NewString())
				f.assertSource(s, false)
				f.exec(`UPDATE booking.final_balance_intents SET original_payment_id=$2 WHERE id=$1`, balanceID, s.payment.ID)
			} else {
				f.assertSource(s, true)
			}
			s.entry, _ = integrationfixture.CreditSupplier(t, ctx, pool, settlementsource.Scope{TenantID: f.tenant, Country: "IN", AccountID: f.vendor, ApplicationRole: "VENDOR"}, s.kind, s.id, f.now)
			table := "booking.creation_intents"
			if s.kind == "FOOD" {
				table = "food.place_intents"
			}
			f.exec(`UPDATE `+table+` SET authorized_terms=jsonb_set(authorized_terms,'{Tender,wallet_points}','"invalid"') WHERE id=$1`, s.id)
			f.assertSource(s, false)
			f.exec(`UPDATE `+table+` SET authorized_terms=$2 WHERE id=$1`, s.id, s.terms)
			// An actual equal-valued customer debit for a different source is
			// still not the purchased source's independent monetary authority.
			siblingSource := walletcash.Source{Kind: s.kind, ID: uuid.NewString()}
			reservation, _, err := f.cash.ReserveBefore(ctx, f.scope(), "sibling-source-reserve-"+s.id, siblingSource, payment.Money{AmountMinor: tc.cash, Currency: "INR"}, f.now.Add(time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			siblingDebit, _, err := f.cash.CommitBefore(ctx, f.scope(), "sibling-source-debit-"+s.id, reservation.ID, f.now.Add(time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			f.exec(`UPDATE `+table+` SET progress=jsonb_set(progress,'{Cash,debit_id}',to_jsonb($2::text)) WHERE id=$1`, s.id, siblingDebit.ID)
			f.assertSource(s, false)
			f.exec(`UPDATE `+table+` SET progress=$2 WHERE id=$1`, s.id, s.progress)
			f.assertSource(s, true)
			if s.kind == "FOOD" {
				for _, malformed := range []string{`"not-an-original-point-count"`, `1.5`, `9007199254740992`, `null`} {
					f.exec(`UPDATE food.place_intents SET authorized_terms=jsonb_set(authorized_terms-'Tender','{WalletPoints}',$2::jsonb) WHERE id=$1`, s.id, malformed)
					f.exec(`UPDATE food.orders SET payment_method='WALLET' WHERE id=$1`, s.id)
					f.assertSource(s, false)
				}
				f.exec(`UPDATE food.place_intents SET authorized_terms=$2 WHERE id=$1`, s.id, s.terms)
				f.exec(`UPDATE food.orders SET payment_method=$2,payment_reference='not-an-original-payment-id' WHERE id=$1`, s.id, s.payment.Method)
				f.assertSource(s, false)
				f.exec(`UPDATE food.orders SET payment_reference=$2 WHERE id=$1`, s.id, s.payment.ID)
				f.assertSource(s, true)
			}
			if tc.name == "booking-advance-mixed" {
				if _, err := f.payments.RequestRefundOnce(ctx, f.payScope(), finalPayment.ID, payment.Money{AmountMinor: 1, Currency: "INR"}, "Original final balance partial return"); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, _, err := f.cash.Refund(ctx, f.scope(), "one-minor-original-source-return-"+s.id, s.cashEntry.ID, walletcash.Source{Kind: s.kind, ID: s.id}, payment.Money{AmountMinor: 1, Currency: "INR"}); err != nil {
					t.Fatal(err)
				}
			}
			f.assertSource(s, false)
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			if _, err = tx.Exec(ctx, `SET LOCAL ROLE planext4u_fulfillment_runtime`); err != nil {
				t.Fatal(err)
			}
			if _, err = settlementsource.Validate(ctx, tx, settlementsource.Scope{TenantID: f.tenant, Country: "IN", AccountID: f.vendor, ApplicationRole: "VENDOR"}, []settlementsource.Entry{s.entry}); !errors.Is(err, settlementsource.ErrIneligible) {
				t.Fatal("previous supplier credit remained funded after original tender return", err)
			}
		})
	}
	// Source-reader outages must not masquerade as confirmed lost entitlement.
	adminPool := integrationfixture.RuntimePool(t, ctx, pool, "planext4u_admin_runtime")
	reader, err := franchise.NewService(adminPool, func() time.Time { return f.now })
	if err != nil {
		t.Fatal(err)
	}
	if err = reader.Ready(ctx); err != nil {
		t.Fatal("paired source readiness", err)
	}
	if _, err = pool.Exec(ctx, `REVOKE SELECT ON booking.franchise_cash_tenders FROM planext4u_admin_runtime,planext4u_fulfillment_runtime`); err != nil {
		t.Fatal(err)
	}
	if err = reader.Ready(ctx); err == nil || errors.Is(err, franchise.ErrIncomplete) {
		t.Fatal("readiness hid missing actual reader grant", err)
	}
	for _, role := range []string{"planext4u_admin_runtime", "planext4u_fulfillment_runtime"} {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(ctx, "SET LOCAL ROLE "+role); err != nil {
			tx.Rollback(ctx)
			t.Fatal(err)
		}
		_, err = franchise.ValidateEarnedSource(ctx, tx, f.tenant, "IN", first.kind, first.id)
		tx.Rollback(ctx)
		var pg *pgconn.PgError
		if !errors.As(err, &pg) || pg.Code != "42501" || errors.Is(err, franchise.ErrIncomplete) {
			t.Fatal("dependency outage became lost earned-source authority", role, err)
		}
	}
}
