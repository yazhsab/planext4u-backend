//go:build integration

package booking

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/bookingbalance"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/purchasetender"
	"github.com/yazhsab/planext4u-backend/internal/settlementsource"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
	"github.com/yazhsab/planext4u-backend/internal/walletcash"
)

func TestPostgresBookingReviewedMixedTenderRecoveryAndOriginalAccounting(t *testing.T) {
	ctx, pool := integrationfixture.Database(t, "BOOKING_CASH_TENDER_DATABASE_TEST_URL")
	bookingPool := integrationfixture.RuntimePool(t, ctx, pool, "planext4u_booking_runtime")
	paymentPool := integrationfixture.RuntimePool(t, ctx, pool, "planext4u_payment_runtime")
	sourcePool := integrationfixture.RuntimePool(t, ctx, pool, "planext4u_fulfillment_runtime")
	pointsPool := integrationfixture.RuntimePool(t, ctx, pool, "planext4u_wallet_runtime")
	setup := func(advance bool) (*bookingCreateFixture, *walletcash.Service, string) {
		t.Helper()
		f := newBookingCreateFixture(t, pool)
		var provider string
		if err := pool.QueryRow(ctx, `SELECT provider_id::text FROM booking.offerings WHERE id=$1`, f.offeringID).Scan(&provider); err != nil {
			t.Fatal(err)
		}
		if advance {
			if err := f.service.ReleaseHold(f.scope, f.holdID); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, `UPDATE booking.offerings SET payment_mode='ADVANCE' WHERE id=$1`, f.offeringID); err != nil {
				t.Fatal(err)
			}
			h, _, err := f.service.Hold(f.scope, "review-advance-hold-"+uuid.NewString(), f.slotID, "600001")
			if err != nil {
				t.Fatal(err)
			}
			f.holdID, f.holdQuoteFingerprint = h.ID, h.PriceQuote.Fingerprint
		}
		supplier, auth, policy := integrationfixture.SupplierAuthority(t, ctx, pool, f.clock, f.scope.TenantID, f.scope.CustomerID, provider, "BOOKING")
		rate := int64(4000)
		policy.ExpectedRevision, policy.Version = 1, "reviewed-booking-terms-v2"
		policy.TierRates[0].WalletRedemptionBasisPoints = &rate
		auth.ChangeID = uuid.NewString()
		integrationfixture.PublishSupplier(t, ctx, supplier, auth, policy)
		f.payments, _ = payment.NewPostgresService(paymentPool, f.clock, map[payment.Method][]byte{payment.MethodRazorpay: f.secret}, map[payment.Method]payment.ProviderInitializer{payment.MethodRazorpay: f.provider})
		f.points, _ = wallet.NewPostgresService(pointsPool, f.clock, wallet.RewardPolicy{}, wallet.Program{})
		cash := integrationfixture.CashWallet(t, ctx, pool, f.payments, f.clock)
		integrationfixture.FundCash(t, ctx, cash, walletcash.Scope{TenantID: f.scope.TenantID, Country: "IN", CustomerID: f.scope.CustomerID}, 100000, func(p payment.Payment) payment.Payment {
			f.capture(t, p)
			got, e := f.payments.Get(payment.Scope{TenantID: f.scope.TenantID, Country: "IN", CustomerID: f.scope.CustomerID}, p.ID)
			if e != nil {
				t.Fatal(e)
			}
			return got
		})
		f.service, _ = NewPostgresService(bookingPool, f.payments, f.points, f.clock, []byte("booking-otp-test-key-32-bytes!!!"))
		f.service.SetSupplierTermsAuthorizer(supplier)
		f.service.SetMonetaryWallet(cash)
		f.service.SetPayerResolver(func(context.Context, Scope) (payment.Payer, error) {
			return payment.Payer{Email: "booking-tender@example.test"}, nil
		})
		if err := f.service.Ready(ctx); err != nil {
			t.Fatal("reviewed readiness", err)
		}
		return f, cash, provider
	}
	request := func(f *bookingCreateFixture, points, cash int64) CreateBookingRequest {
		t.Helper()
		q, e := f.service.TenderQuote(f.scope, f.holdID, purchasetender.QuoteRequest{WalletPoints: points, CashWalletMinor: cash})
		if e != nil {
			t.Fatal("review", e)
		}
		r := f.request(q.PaymentMethod)
		r.WalletPoints, r.CashWalletMinor, r.TenderFingerprint = points, cash, q.Fingerprint
		return r
	}
	t.Run("single-booking-owner-connection-does-not-reborrow-during-authorization-or-confirmation", func(t *testing.T) {
		f, cash, _ := setup(false)
		cfg := bookingPool.Config()
		cfg.MaxConns = 1
		single, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer single.Close()
		f.service.pool = single
		r := request(f, 100, 20000)
		bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		v, _, err := f.service.Create(bounded, f.scope, f.key, r)
		if err != nil || v.Payment.Amount.AmountMinor != 20000 {
			t.Fatal("single owner connection authorization or publication reborrowed its held connection", v, err)
		}
		f.capture(t, v.Payment)
		v, _, err = f.service.ConfirmPayment(f.scope, "single-owner-point-receipt-confirm", v.ID, v.Revision)
		if err != nil || v.Status != StatusRequested {
			t.Fatal("single owner connection confirmation reborrowed its held connection", v, err)
		}
		v, _, err = f.service.Cancel(f.scope, "single-owner-cancellation-confirm", v.ID, v.Revision, "Synthetic single owner connection cancellation")
		if err != nil || v.Status != StatusCancelled {
			t.Fatal("single owner connection cancellation did not complete", v, err)
		}
		a, err := cash.Account(ctx, walletcash.Scope{TenantID: f.scope.TenantID, Country: "IN", CustomerID: f.scope.CustomerID})
		if err != nil || a.BalanceMinor != 100000 {
			t.Fatal("single-owner compensation lost cash", a, err)
		}
	})
	for _, mode := range []string{"legacy-bank", "reviewed-active-recovery", "new-reviewed-consent"} {
		t.Run("readiness-outage-"+mode, func(t *testing.T) {
			f, cash, _ := setup(false)
			fault := &bookingCashReadyOutage{MonetaryWallet: cash}
			if mode == "legacy-bank" {
				f.service.SetMonetaryWallet(nil)
				r := f.request(payment.MethodRazorpay)
				original, _, err := f.service.Create(ctx, f.scope, f.key, r)
				if err != nil {
					t.Fatal(err)
				}
				f.service.SetMonetaryWallet(fault)
				replayed, replay, err := f.service.Create(ctx, f.scope, f.key, r)
				if err != nil || !replay || replayed.ID != original.ID || fault.calls.Load() != 0 {
					t.Fatal("legacy receipt replay depended on new tender readiness", replayed, replay, err, fault.calls.Load())
				}
				return
			}
			r := request(f, 100, 20000)
			if mode == "reviewed-active-recovery" {
				f.service.SetMonetaryWallet(&bookingCashLostACK{MonetaryWallet: cash, stage: "commit"})
				if _, _, err := f.service.Create(ctx, f.scope, f.key, r); !errors.Is(err, ErrCreationPending) {
					t.Fatal(err)
				}
				f.service.SetMonetaryWallet(fault)
				v, replay, err := f.service.Create(ctx, f.scope, f.key, r)
				if err != nil || !replay || v.Tender == nil || v.Payment.Amount.AmountMinor != 20000 || fault.calls.Load() != 0 {
					t.Fatal("durable reviewed receipt recovery rechecked new authorization readiness", v, replay, err, fault.calls.Load())
				}
				return
			}
			f.service.SetMonetaryWallet(fault)
			if _, _, err := f.service.Create(ctx, f.scope, f.key, r); !errors.Is(err, payment.ErrProviderUnavailable) || fault.calls.Load() != 1 {
				t.Fatal("new consent bypassed failed readiness", err, fault.calls.Load())
			}
			var count int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM booking.creation_intents WHERE tenant_id=$1`, f.scope.TenantID).Scan(&count); err != nil || count != 0 {
				t.Fatal("unready new consent persisted financial authorization", count, err)
			}
		})
	}
	t.Run("scope-cap-and-stale-review-before-effects", func(t *testing.T) {
		f, _, _ := setup(true)
		if _, _, e := f.service.Create(ctx, f.scope, f.key, f.request(payment.MethodWallet)); !errors.Is(e, ErrTenderChanged) && !errors.Is(e, purchasetender.ErrInvalid) {
			t.Fatal("old wallet shape bypassed review", e)
		}
		if _, e := f.service.TenderQuote(f.scope, f.holdID, purchasetender.QuoteRequest{WalletPoints: 41}); !errors.Is(e, purchasetender.ErrPointsCap) {
			t.Fatal("unpaid final-price cap used for deposit", e)
		}
		other := f.scope
		other.CustomerID = uuid.NewString()
		if _, e := f.service.TenderQuote(other, f.holdID, purchasetender.QuoteRequest{}); !errors.Is(e, ErrHoldNotFound) {
			t.Fatal("cross owner quote", e)
		}
		r := request(f, 20, 3000)
		if _, e := pool.Exec(ctx, `UPDATE booking.policies SET wallet_point_value_minor=101 WHERE tenant_id=$1`, f.scope.TenantID); e != nil {
			t.Fatal(e)
		}
		if _, _, e := f.service.Create(ctx, f.scope, f.key, r); !errors.Is(e, ErrTenderChanged) {
			t.Fatal("stale conversion charged", e)
		}
		var n int
		if e := pool.QueryRow(ctx, `SELECT count(*) FROM booking.creation_intents WHERE tenant_id=$1`, f.scope.TenantID).Scan(&n); e != nil || n != 0 {
			t.Fatal("preview moved money", n, e)
		}
	})
	for _, stage := range []string{"reserve", "commit", "refund"} {
		t.Run("lost-"+stage+"-acknowledgement", func(t *testing.T) {
			f, cash, _ := setup(false)
			r := request(f, 100, 20000)
			fault := &bookingCashLostACK{MonetaryWallet: cash, stage: stage}
			f.service.SetMonetaryWallet(fault)
			v, _, e := f.service.Create(ctx, f.scope, f.key, r)
			if stage != "refund" {
				if !errors.Is(e, ErrCreationPending) {
					t.Fatal("uncertain effect not retained", e)
				}
				f.advance(3 * time.Second)
				old := f.service
				f.service, _ = NewPostgresService(bookingPool, f.payments, f.points, f.clock, []byte("booking-otp-test-key-32-bytes!!!"))
				f.service.SetSupplierTermsAuthorizer(old.supplierTerms)
				f.service.SetMonetaryWallet(cash)
				f.service.SetPayerResolver(old.payerResolver)
				if n, e := f.service.RecoverCreateIntents(ctx, 10); e != nil || n != 1 {
					t.Fatal("restart", n, e)
				}
				v, _, e = f.service.Create(ctx, f.scope, f.key, r)
			}
			if e != nil || v.Tender == nil || v.AmountDue.AmountMinor != 50000 || v.Payment.Amount.AmountMinor != 20000 || v.Tender.WalletApplied.AmountMinor != 10000 || v.Tender.CashWalletApplied.AmountMinor != 20000 {
				t.Fatal("original allocation changed", v, e)
			}
			f.capture(t, v.Payment)
			v, _, e = f.service.ConfirmPayment(f.scope, "confirm-reviewed-booking", v.ID, v.Revision)
			if e != nil {
				t.Fatal(e)
			}
			if stage == "refund" {
				f.service.SetMonetaryWallet(fault)
			}
			v, _, e = f.service.Cancel(f.scope, "cancel-reviewed-booking", v.ID, v.Revision, "Synthetic cancellation acceptance")
			if e != nil {
				t.Fatal(e)
			}
			for range 3 {
				_, _ = f.service.RecoverCancellations(ctx, 10)
				f.advance(10 * time.Second)
			}
			a, e := cash.Account(ctx, walletcash.Scope{TenantID: f.scope.TenantID, Country: "IN", CustomerID: f.scope.CustomerID})
			if e != nil || a.BalanceMinor != 100000 {
				t.Fatal("cash not exactly returned", a, e)
			}
			aPoints, e := f.points.Account(wallet.Scope{TenantID: f.scope.TenantID, Country: "IN", CustomerID: f.scope.CustomerID})
			if e != nil || aPoints.Balance != 1000 {
				t.Fatal("points not exactly returned", aPoints, e)
			}
			paid := f.currentPayment(t)
			if paid.RefundAmount == nil || paid.RefundAmount.AmountMinor != 20000 || f.provider.inits.Load() != 2 || f.provider.refunds.Load() != 1 {
				t.Fatal("refund gross or duplicate external charge", paid, f.provider.inits.Load(), f.provider.refunds.Load())
			}
		})
	}
	t.Run("expired-consent-compensates-committed-cash-without-provider", func(t *testing.T) {
		f, cash, _ := setup(false)
		r := request(f, 100, 20000)
		f.service.SetMonetaryWallet(&bookingCashLostACK{MonetaryWallet: cash, stage: "commit"})
		if _, _, err := f.service.Create(ctx, f.scope, f.key, r); !errors.Is(err, ErrCreationPending) {
			t.Fatal("lost committed cash not retained", err)
		}
		f.advance(11 * time.Minute)
		f.service.SetMonetaryWallet(cash)
		if n, err := f.service.RecoverCreateIntents(ctx, 10); err != nil || n != 1 {
			t.Fatal("expired original intent not compensated", n, err)
		}
		a, err := cash.Account(ctx, walletcash.Scope{TenantID: f.scope.TenantID, Country: "IN", CustomerID: f.scope.CustomerID})
		if err != nil || a.BalanceMinor != 100000 || f.provider.inits.Load() != 1 {
			t.Fatal("expired tender initialized provider or lost wallet money", a, f.provider.inits.Load(), err)
		}
		points, err := f.points.Account(wallet.Scope{TenantID: f.scope.TenantID, Country: "IN", CustomerID: f.scope.CustomerID})
		if err != nil || points.Balance != 1000 {
			t.Fatal("expired points not returned", points, err)
		}
		var state, status string
		if err = pool.QueryRow(ctx, `SELECT i.state,h.status FROM booking.creation_intents i JOIN booking.slot_holds h ON h.id=i.hold_id WHERE i.tenant_id=$1`, f.scope.TenantID).Scan(&state, &status); err != nil || state != "CANCELLED" || status != "RELEASED" {
			t.Fatal("capacity not durably released", state, status, err)
		}
	})
	t.Run("concurrent-distinct-bookings-cannot-overspend-original-cash", func(t *testing.T) {
		f, cash, provider := setup(false)
		requests := []CreateBookingRequest{request(f, 0, 50000)}
		keys := []string{f.key}
		for i := 1; i <= 2; i++ {
			id := uuid.NewString()
			start := f.clock().Add(time.Duration(24+i*2) * time.Hour)
			if _, err := pool.Exec(ctx, `INSERT INTO booking.slots(id,offering_id,provider_id,starts_at,ends_at,timezone,capacity,buffer_minutes,policy_version,provider_revision) VALUES($1,$2,$3,$4,$5,'Asia/Kolkata',1,15,'policy-v1',1)`, id, f.offeringID, provider, start, start.Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			hold, _, err := f.service.Hold(f.scope, "concurrent-original-hold-"+id, id, "600001")
			if err != nil {
				t.Fatal(err)
			}
			q, err := f.service.TenderQuote(f.scope, hold.ID, purchasetender.QuoteRequest{CashWalletMinor: 50000})
			if err != nil {
				t.Fatal(err)
			}
			requests = append(requests, CreateBookingRequest{HoldID: hold.ID, AddressID: f.addressID, PaymentMethod: q.PaymentMethod, HoldQuoteFingerprint: hold.PriceQuote.Fingerprint, CashWalletMinor: 50000, TenderFingerprint: q.Fingerprint})
			keys = append(keys, "concurrent-original-create-"+id)
		}
		var wg sync.WaitGroup
		fail := make(chan error, 3)
		for i, r := range requests {
			wg.Add(1)
			go func(i int, r CreateBookingRequest) {
				defer wg.Done()
				_, _, err := f.service.Create(ctx, f.scope, keys[i], r)
				if err != nil && !errors.Is(err, ErrCreationPending) {
					fail <- err
				}
			}(i, r)
		}
		wg.Wait()
		close(fail)
		for err := range fail {
			t.Fatal(err)
		}
		a, err := cash.Account(ctx, walletcash.Scope{TenantID: f.scope.TenantID, Country: "IN", CustomerID: f.scope.CustomerID})
		var count int
		e := pool.QueryRow(ctx, `SELECT count(*) FROM booking.bookings WHERE tenant_id=$1`, f.scope.TenantID).Scan(&count)
		if err != nil || e != nil || a.BalanceMinor != 0 || a.AvailableMinor != 0 || count != 2 || f.provider.inits.Load() != 1 {
			t.Fatal("distinct intents overspent cash", a, count, f.provider.inits.Load(), err, e)
		}
	})
	for _, cause := range []string{"points-reversal", "cash-return", "funding-refund", "forged-plan", "forged-payment", "sibling-cash-receipt"} {
		t.Run("advance-deposit-authority-"+cause, func(t *testing.T) {
			f, cash, _ := setup(true)
			r := request(f, 20, 3000)
			v, _, err := f.service.Create(ctx, f.scope, f.key, r)
			if err != nil {
				t.Fatal(err)
			}
			f.capture(t, v.Payment)
			v, _, err = f.service.ConfirmPayment(f.scope, "deposit-source-confirm", v.ID, v.Revision)
			if err != nil {
				t.Fatal(err)
			}
			balance, err := bookingbalance.NewService(bookingPool, f.payments, f.clock)
			if err != nil {
				t.Fatal(err)
			}
			balance.SetMonetaryWallet(cash)
			balance.SetPayerResolver(func(context.Context, bookingbalance.Scope) (payment.Payer, error) {
				return payment.Payer{Email: "deposit-guard@example.test"}, nil
			})
			bs := bookingbalance.Scope{TenantID: f.scope.TenantID, Country: "IN", CustomerID: f.scope.CustomerID}
			view, err := balance.Get(ctx, bs, v.ID)
			if err != nil || view.State != "AVAILABLE" || view.Balance.AmountMinor != 40000 {
				t.Fatal("original mixed deposit unavailable", view, err)
			}
			original, err := f.service.loadBooking(ctx, bookingPool, v.ID, false)
			if err != nil {
				t.Fatal(err)
			}
			ws := walletcash.Scope{TenantID: f.scope.TenantID, Country: "IN", CustomerID: f.scope.CustomerID}
			switch cause {
			case "points-reversal":
				_, _, err = f.points.ReverseDebit(wallet.Scope{TenantID: f.scope.TenantID, Country: "IN", CustomerID: f.scope.CustomerID}, "actual-deposit-point-return", original.walletDebit.ID, v.ID)
			case "cash-return":
				_, _, err = cash.Refund(ctx, ws, "actual-deposit-cash-return", original.cashProgress.DebitID, walletcash.Source{Kind: "BOOKING", ID: v.ID}, payment.Money{AmountMinor: 1, Currency: "INR"})
			case "funding-refund":
				var id string
				err = pool.QueryRow(ctx, `SELECT id::text FROM payment.payments WHERE tenant_id=$1 AND amount_minor=100000`, f.scope.TenantID).Scan(&id)
				if err == nil {
					_, err = pool.Exec(ctx, `UPDATE payment.payments SET status='REFUND_SUBMITTED',refund_amount_minor=100000 WHERE id=$1`, id)
					if err == nil {
						p, e := f.payments.Get(payment.Scope{TenantID: f.scope.TenantID, Country: "IN", CustomerID: f.scope.CustomerID}, id)
						if e != nil {
							t.Fatal(e)
						}
						raw, _ := json.Marshal(payment.ProviderEvent{EventID: "actual-funding-return-" + id, PaymentID: id, ProviderReference: p.ProviderReference, ProviderTransactionReference: p.ProviderTransactionReference, Status: payment.StatusRefunded, AmountMinor: 100000, Currency: "INR"})
						actual, _, e := f.payments.HandleWebhook(payment.MethodRazorpay, payment.Sign(f.secret, raw), raw)
						err = e
						if err == nil {
							err = cash.ApplyProviderOutcome(ctx, actual)
						}
					}
				}
			case "forged-plan":
				_, err = pool.Exec(ctx, `UPDATE booking.creation_intents SET authorized_terms=jsonb_set(authorized_terms,'{Tender,external_due,amount_minor}','5001'::jsonb) WHERE id=$1`, v.ID)
			case "forged-payment":
				_, err = pool.Exec(ctx, `UPDATE booking.bookings SET payment_snapshot=jsonb_set(payment_snapshot,'{amount,amount_minor}','10000'::jsonb) WHERE id=$1`, v.ID)
			case "sibling-cash-receipt":
				_, err = pool.Exec(ctx, `UPDATE booking.creation_intents SET progress=jsonb_set(progress,'{Cash,debit_id}',to_jsonb($2::text)) WHERE id=$1`, v.ID, uuid.NewString())
			}
			if err != nil {
				t.Fatal("revoke original deposit", err)
			}
			view, err = balance.Get(ctx, bs, v.ID)
			if err != nil || view.State != "DEPOSIT_REVIEW_REQUIRED" {
				t.Fatal("revoked deposit accepted", cause, view, err)
			}
			before := f.provider.inits.Load()
			_, _, err = balance.Collect(ctx, bs, "blocked-final-consent-"+cause, v.ID, bookingbalance.Request{ExpectedRevision: v.Revision, PaymentMethod: payment.MethodRazorpay})
			if err == nil || f.provider.inits.Load() != before {
				t.Fatal("invalid deposit started another provider charge", cause, err)
			}
		})
	}
	for _, mode := range []string{"full-mixed", "full-cash-only", "full-points-and-cash", "advance-mixed"} {
		t.Run("actual-source-"+mode, func(t *testing.T) {
			advance := mode == "advance-mixed"
			f, cashWallet, provider := setup(advance)
			points, cash := int64(100), int64(20000)
			if mode == "full-cash-only" {
				points, cash = 0, 50000
			}
			if mode == "full-points-and-cash" {
				points, cash = 100, 40000
			}
			if advance {
				points, cash = 20, 3000
			}
			r := request(f, points, cash)
			var wg sync.WaitGroup
			errs := make(chan error, 4)
			for range 4 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					_, _, e := f.service.Create(ctx, f.scope, f.key, r)
					if e != nil && !errors.Is(e, ErrCreationPending) {
						errs <- e
					}
				}()
			}
			wg.Wait()
			close(errs)
			for e := range errs {
				t.Fatal(e)
			}
			v, _, e := f.service.Create(ctx, f.scope, f.key, r)
			if e != nil {
				t.Fatal(e)
			}
			if v.Payment.Amount.AmountMinor > 0 {
				f.capture(t, v.Payment)
				v, _, e = f.service.ConfirmPayment(f.scope, "confirm-source-booking", v.ID, v.Revision)
				if e != nil {
					t.Fatal(e)
				}
			}
			v = completeSupplierBooking(t, f, v, provider)
			scope := settlementsource.Scope{TenantID: f.scope.TenantID, Country: "IN", AccountID: provider, ApplicationRole: "VENDOR"}
			if advance {
				tx, _ := sourcePool.Begin(ctx)
				_, e = settlementsource.LoadSupplierPayable(ctx, tx, scope, "BOOKING", v.ID)
				tx.Rollback(ctx)
				if !errors.Is(e, settlementsource.ErrIneligible) {
					t.Fatal("deposit funded full service", e)
				}
				balance, e := bookingbalance.NewService(bookingPool, f.payments, f.clock)
				if e != nil {
					t.Fatal(e)
				}
				balance.SetMonetaryWallet(cashWallet)
				balance.SetPayerResolver(func(context.Context, bookingbalance.Scope) (payment.Payer, error) {
					return payment.Payer{Email: "booking-balance@example.test"}, nil
				})
				bs := bookingbalance.Scope{TenantID: f.scope.TenantID, Country: "IN", CustomerID: f.scope.CustomerID}
				view, e := balance.Get(ctx, bs, v.ID)
				if e != nil || view.Balance.AmountMinor != 40000 {
					t.Fatal("final balance changed", view, e)
				}
				view, _, e = balance.Collect(ctx, bs, "reviewed-booking-final-consent", v.ID, bookingbalance.Request{ExpectedRevision: view.BookingRevision, PaymentMethod: payment.MethodRazorpay})
				if e != nil || view.Payment == nil {
					t.Fatal(view, e)
				}
				f.capture(t, *view.Payment)
				actual, _ := f.payments.Get(payment.Scope{TenantID: f.scope.TenantID, Country: "IN", CustomerID: f.scope.CustomerID}, view.Payment.ID)
				if e = balance.ApplyProviderOutcome(ctx, actual); e != nil {
					t.Fatal(e)
				}
			}
			entry, proof := integrationfixture.CreditSupplier(t, ctx, pool, scope, "BOOKING", v.ID, f.clock())
			if entry.GrossMinor != 50000 || proof.AmountMinor != 45000 {
				t.Fatal("supplier earned terms changed", entry, proof)
			}
		})
	}
}

type bookingCashLostACK struct {
	purchasetender.MonetaryWallet
	stage string
	lost  atomic.Bool
}

func (w *bookingCashLostACK) ReserveBefore(ctx context.Context, s walletcash.Scope, k string, src walletcash.Source, m payment.Money, d time.Time) (walletcash.Reservation, bool, error) {
	v, r, e := w.MonetaryWallet.ReserveBefore(ctx, s, k, src, m, d)
	if e == nil && w.stage == "reserve" && w.lost.CompareAndSwap(false, true) {
		return walletcash.Reservation{}, false, errors.New("synthetic reserve acknowledgement lost")
	}
	return v, r, e
}
func (w *bookingCashLostACK) CommitBefore(ctx context.Context, s walletcash.Scope, k, id string, d time.Time) (walletcash.Entry, bool, error) {
	v, r, e := w.MonetaryWallet.CommitBefore(ctx, s, k, id, d)
	if e == nil && w.stage == "commit" && w.lost.CompareAndSwap(false, true) {
		return walletcash.Entry{}, false, errors.New("synthetic commit acknowledgement lost")
	}
	return v, r, e
}
func (w *bookingCashLostACK) Refund(ctx context.Context, s walletcash.Scope, k, id string, src walletcash.Source, m payment.Money) (walletcash.Entry, bool, error) {
	v, r, e := w.MonetaryWallet.Refund(ctx, s, k, id, src, m)
	if e == nil && w.stage == "refund" && w.lost.CompareAndSwap(false, true) {
		return walletcash.Entry{}, false, errors.New("synthetic refund acknowledgement lost")
	}
	return v, r, e
}

type bookingCashReadyOutage struct {
	purchasetender.MonetaryWallet
	calls atomic.Int64
}

func (w *bookingCashReadyOutage) PurchaseAuthorizationReady(context.Context) error {
	w.calls.Add(1)
	return errors.New("synthetic new cash schema readiness outage")
}
