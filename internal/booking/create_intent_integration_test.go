//go:build integration

package booking

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

func TestPostgresBookingCreationRecoversRealFinancialCrashWindows(t *testing.T) {
	dsn := os.Getenv("BOOKING_CREATION_DATABASE_TEST_URL")
	if dsn == "" {
		t.Skip("BOOKING_CREATION_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	migrationRoot := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if migrationRoot == "" {
		migrationRoot = "../../migrations"
	}
	catalogue, err := migrations.Discover(migrationRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	runner, err := migrations.NewRunner(conn.Conn())
	if err != nil {
		t.Fatal(err)
	}
	if err = runner.Up(ctx, catalogue, "all"); err != nil {
		t.Fatal(err)
	}
	conn.Release()
	for _, stage := range []string{"authorization", "wallet", "payment-reference", "source", "finish"} {
		t.Run(stage, func(t *testing.T) {
			f := newBookingCreateFixture(t, pool)
			var drop func()
			switch stage {
			case "authorization":
				drop = failBookingCreateWrite(t, pool, "creation_intents", "TRUE")
			case "wallet":
				f.service.wallet = &lostBookingDebit{PostgresService: f.points}
			case "payment-reference":
				drop = failBookingCreateWrite(t, pool, "creation_intents", `NEW.progress->>'PaymentID' IS NOT NULL`)
			case "source":
				drop = failBookingCreateWrite(t, pool, "bookings", "TRUE")
			case "finish":
				drop = failBookingCreateWrite(t, pool, "creation_intents", `NEW.state='COMPLETED'`)
			}
			_, _, err := f.service.Create(ctx, f.scope, f.key, f.request(payment.MethodWallet))
			if err == nil {
				t.Fatal("fault was not reached")
			}
			if drop != nil {
				drop()
			}
			if stage == "authorization" {
				f.assertMoney(t, 0, 0, 1000)
				return
			}
			if !errors.Is(err, ErrCreationPending) {
				t.Fatalf("missing recoverable pending response: %v", err)
			}
			// Change current policy and saved address after authorization. The amount,
			// points, destination and free reschedules must remain frozen.
			if _, err = pool.Exec(ctx, `UPDATE booking.policies SET wallet_point_value_minor=1000,maximum_free_reschedules=0 WHERE tenant_id=$1`, f.scope.TenantID); err != nil {
				t.Fatal(err)
			}
			if _, err = pool.Exec(ctx, `UPDATE commerce.customer_addresses SET line1='Changed after authorization',revision=revision+1 WHERE id=$1`, f.addressID); err != nil {
				t.Fatal(err)
			}
			f.advance(3 * time.Second)
			f.restart(t)
			if count, err := f.service.RecoverCreateIntents(ctx, 10); err != nil || count != 1 {
				t.Fatalf("recovery: %d %v", count, err)
			}
			value, replay, err := f.service.Create(ctx, f.scope, f.key, f.request(payment.MethodWallet))
			if err != nil || !replay || value.Status != StatusRequested || value.AmountDue.AmountMinor != 50000 || value.ServiceAddress.Line1 != "42 Service Lane" || value.FreeReschedulesLeft != 2 {
				t.Fatalf("frozen source: %+v %t %v", value, replay, err)
			}
			f.assertMoney(t, 1, 1, 500)
			changed := f.request(payment.MethodRazorpay)
			if _, _, err = f.service.Create(ctx, f.scope, f.key, changed); !errors.Is(err, ErrIdempotencyConflict) {
				t.Fatalf("changed command reused: %v", err)
			}
			if _, _, err = f.service.Create(ctx, f.scope, f.key+"-different", f.request(payment.MethodWallet)); !errors.Is(err, ErrInvalidTransition) {
				t.Fatalf("second charge for consumed hold: %v", err)
			}
			other := f.scope
			other.CustomerID = uuid.NewString()
			if _, _, err = f.service.Create(ctx, other, f.key, f.request(payment.MethodWallet)); !errors.Is(err, ErrHoldNotFound) {
				t.Fatalf("cross subject intent: %v", err)
			}
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = tx.Exec(ctx, `SET LOCAL ROLE planext4u_booking_runtime`); err != nil {
				t.Fatal(err)
			}
			if _, err = tx.Exec(ctx, `UPDATE booking.creation_intents SET authorized_terms='{}' WHERE tenant_id=$1`, f.scope.TenantID); err == nil {
				t.Fatal("runtime can rewrite frozen financial terms")
			}
			_ = tx.Rollback(ctx)
		})
	}
	t.Run("expired-debit-no-new-payment", func(t *testing.T) {
		f := newBookingCreateFixture(t, pool)
		f.service.wallet = &lostBookingDebit{PostgresService: f.points}
		if _, _, err := f.service.Create(ctx, f.scope, f.key, f.request(payment.MethodWallet)); !errors.Is(err, ErrCreationPending) {
			t.Fatal(err)
		}
		f.advance(11 * time.Minute)
		f.restart(t)
		other := f.scope
		other.CustomerID = uuid.NewString()
		if _, _, err := f.service.Hold(other, "expired-intent-still-reserves-capacity", f.slotID, "600001"); !errors.Is(err, ErrSlotUnavailable) {
			t.Fatalf("orphaned intent capacity reused: %v", err)
		}
		if count, err := f.service.RecoverCreateIntents(ctx, 10); err != nil || count != 1 {
			t.Fatalf("expired recovery: %d %v", count, err)
		}
		f.assertMoney(t, 0, 1, 1000)
		if _, _, err := f.service.Create(ctx, f.scope, f.key, f.request(payment.MethodWallet)); !errors.Is(err, ErrHoldExpired) {
			t.Fatalf("expired request started new charge: %v", err)
		}
		if _, _, err := f.service.Hold(other, "expired-intent-released-capacity-001", f.slotID, "600001"); err != nil {
			t.Fatalf("compensated capacity retained: %v", err)
		}
	})
	t.Run("capture-before-source-and-expiry", func(t *testing.T) {
		f := newBookingCreateFixture(t, pool)
		drop := failBookingCreateWrite(t, pool, "bookings", "TRUE")
		if _, _, err := f.service.Create(ctx, f.scope, f.key, f.request(payment.MethodRazorpay)); !errors.Is(err, ErrCreationPending) {
			t.Fatal(err)
		}
		drop()
		actual := f.currentPayment(t)
		f.capture(t, actual)
		f.advance(11 * time.Minute)
		f.restart(t)
		if count, err := f.service.RecoverCreateIntents(ctx, 10); err != nil || count != 1 {
			t.Fatalf("captured recovery: %d %v", count, err)
		}
		value, _, err := f.service.Create(ctx, f.scope, f.key, f.request(payment.MethodRazorpay))
		if err != nil || value.Status != StatusRequested || value.Payment.ID != actual.ID {
			t.Fatalf("captured source lost: %+v %v", value, err)
		}
		if f.provider.inits.Load() != 1 {
			t.Fatalf("provider reinitialized %d times", f.provider.inits.Load())
		}
		f.assertMoney(t, 1, 0, 1000)
	})
	t.Run("slot-invalid-after-capture-compensates-durably", func(t *testing.T) {
		f := newBookingCreateFixture(t, pool)
		drop := failBookingCreateWrite(t, pool, "bookings", "TRUE")
		if _, _, err := f.service.Create(ctx, f.scope, f.key, f.request(payment.MethodRazorpay)); !errors.Is(err, ErrCreationPending) {
			t.Fatal(err)
		}
		drop()
		f.capture(t, f.currentPayment(t))
		if _, err := pool.Exec(ctx, `UPDATE booking.offerings SET active=false WHERE id=$1`, f.offeringID); err != nil {
			t.Fatal(err)
		}
		f.advance(3 * time.Second)
		f.restart(t)
		if count, err := f.service.RecoverCreateIntents(ctx, 10); err != nil || count != 1 {
			t.Fatalf("compensation recovery: %d %v", count, err)
		}
		value, replay, err := f.service.Create(ctx, f.scope, f.key, f.request(payment.MethodRazorpay))
		if err != nil || !replay || value.Status != StatusCancelled || value.Payment.Status != payment.StatusRefundSubmitted || f.provider.refunds.Load() != 1 {
			t.Fatalf("invalid appointment not compensated: %+v %t %v", value, replay, err)
		}
		if count, err := f.service.RecoverCreateIntents(ctx, 10); err != nil || count != 0 {
			t.Fatalf("settled compensation repeated: %d %v", count, err)
		}
		f.assertMoney(t, 1, 0, 1000)
	})
	t.Run("slow-payer-cannot-start-expired-charge", func(t *testing.T) {
		f := newBookingCreateFixture(t, pool)
		if err = f.payments.SetWalletRefundAuthority(f.points); err != nil {
			t.Fatal(err)
		}
		f.service.SetPayerResolver(func(context.Context, Scope) (payment.Payer, error) {
			f.advance(11 * time.Minute)
			return payment.Payer{Email: "owned@example.test"}, nil
		})
		if _, _, err := f.service.Create(ctx, f.scope, f.key, f.request(payment.MethodRazorpay)); !errors.Is(err, ErrCreationPending) {
			t.Fatalf("expired payer: %v", err)
		}
		if f.provider.inits.Load() != 0 {
			t.Fatal("new charge started after expiry")
		}
		f.assertMoney(t, 0, 0, 1000)
		f.advance(3 * time.Second)
		f.restart(t)
		if count, err := f.service.RecoverCreateIntents(ctx, 10); err != nil || count != 1 {
			t.Fatalf("expired cleanup: %d %v", count, err)
		}
	})
	t.Run("cancellation-money-failure-restart", func(t *testing.T) {
		f := newBookingCreateFixture(t, pool)
		value, _, err := f.service.Create(ctx, f.scope, f.key, f.request(payment.MethodWallet))
		if err != nil {
			t.Fatal(err)
		}
		f.service.payments = &failedBookingRefund{PostgresService: f.payments}
		pending, _, err := f.service.Cancel(f.scope, "booking-cancel-durable-failure-001", value.ID, value.Revision, "Customer requested cancellation")
		if err != nil || pending.Status != StatusCancelRequested {
			t.Fatalf("cancellation decision lost: %+v %v", pending, err)
		}
		f.assertMoney(t, 1, 1, 1000)
		f.restart(t)
		if count, err := f.service.RecoverCancellations(ctx, 10); err != nil || count != 1 {
			t.Fatalf("cancellation recovery: %d %v", count, err)
		}
		current, err := f.service.loadBooking(ctx, pool, value.ID, false)
		if err != nil || current.Status != StatusCancelled || current.Payment.Status != payment.StatusRefunded {
			t.Fatalf("cancellation not finalized: %+v %v", current, err)
		}
		f.assertMoney(t, 1, 1, 1000)
	})
	t.Run("signed-late-capture-never-revives-cancelled-booking", func(t *testing.T) {
		f := newBookingCreateFixture(t, pool)
		value, _, err := f.service.Create(ctx, f.scope, f.key, f.request(payment.MethodRazorpay))
		if err != nil || value.Status != StatusPendingPayment {
			t.Fatalf("pending source: %+v %v", value, err)
		}
		cancelled, _, err := f.service.Cancel(f.scope, "booking-cancel-before-capture-001", value.ID, value.Revision, "Customer requested cancellation")
		if err != nil || cancelled.Status != StatusCancelled {
			t.Fatalf("cancel source: %+v %v", cancelled, err)
		}
		f.capture(t, f.currentPayment(t))
		actual := f.currentPayment(t)
		wrong := actual
		wrong.OrderReference = uuid.NewString()
		if err = f.service.ApplyProviderOutcome(ctx, wrong); !errors.Is(err, ErrIdempotencyConflict) {
			t.Fatalf("foreign parent accepted: %v", err)
		}
		wrong = actual
		wrong.Amount.AmountMinor++
		if err = f.service.ApplyProviderOutcome(ctx, wrong); !errors.Is(err, ErrIdempotencyConflict) {
			t.Fatalf("wrong money accepted: %v", err)
		}
		if err = f.service.ApplyProviderOutcome(ctx, actual); err != nil {
			t.Fatal(err)
		}
		pending, err := f.service.loadBooking(ctx, pool, value.ID, false)
		if err != nil || pending.Status != StatusCancelRequested {
			t.Fatalf("capture revived cancelled source: %+v %v", pending, err)
		}
		f.restart(t)
		if count, err := f.service.RecoverCancellations(ctx, 10); err != nil || count != 1 {
			t.Fatalf("late capture recovery: %d %v", count, err)
		}
		result, err := f.service.loadBooking(ctx, pool, value.ID, false)
		if err != nil || result.Status != StatusCancelled || result.Payment.Status != payment.StatusRefundSubmitted || f.provider.refunds.Load() != 1 {
			t.Fatalf("late capture not compensated: %+v %v", result, err)
		}
		if err = f.service.ApplyProviderOutcome(ctx, actual); err != nil {
			t.Fatal(err)
		}
		if count, err := f.service.RecoverCancellations(ctx, 10); err != nil || count != 0 {
			t.Fatalf("old capture repeated compensation: %d %v", count, err)
		}
		f.assertMoney(t, 1, 0, 1000)
	})
	t.Run("expiry-decision-before-late-capture", func(t *testing.T) {
		f := newBookingCreateFixture(t, pool)
		value, _, err := f.service.Create(ctx, f.scope, f.key, f.request(payment.MethodRazorpay))
		if err != nil {
			t.Fatal(err)
		}
		f.advance(11 * time.Minute)
		if _, err = f.service.Expire(ctx, 100); err != nil {
			t.Fatal(err)
		}
		pending, err := f.service.loadBooking(ctx, pool, value.ID, false)
		if err != nil || pending.Status != StatusCancelRequested {
			t.Fatalf("expiry decision not durable: %+v %v", pending, err)
		}
		f.capture(t, f.currentPayment(t))
		if err = f.service.ApplyProviderOutcome(ctx, f.currentPayment(t)); err != nil {
			t.Fatal(err)
		}
		if _, err = f.service.RecoverCancellations(ctx, 100); err != nil {
			t.Fatal(err)
		}
		result, err := f.service.loadBooking(ctx, pool, value.ID, false)
		if err != nil || result.Status != StatusCancelled || result.Payment.Status != payment.StatusRefundSubmitted || f.provider.refunds.Load() != 1 {
			t.Fatalf("expired capture revived: %+v %v", result, err)
		}
	})
	t.Run("closed-intent-late-capture-remains-cancelled", func(t *testing.T) {
		f := newBookingCreateFixture(t, pool)
		intent, _, _, err := f.service.authorizeCreate(ctx, f.scope, f.key, f.request(payment.MethodRazorpay))
		if err != nil {
			t.Fatal(err)
		}
		// Persist a genuine provider payment whose original source ACK was lost,
		// then model a historical closed recovery decision before the callback.
		if _, _, err = f.service.createBookingPaymentBefore(ctx, f.scope, createEffectKey(intent, "payment"), intent.ID, payment.MethodRazorpay, payment.Money{AmountMinor: 50000, Currency: "INR"}, intent.ExpiresAt); err != nil {
			t.Fatal(err)
		}
		if _, err = pool.Exec(ctx, `UPDATE booking.creation_intents SET state='CANCELLED',next_attempt_at=NULL WHERE id=$1`, intent.ID); err != nil {
			t.Fatal(err)
		}
		f.capture(t, f.currentPayment(t))
		if err = f.service.ApplyProviderOutcome(ctx, f.currentPayment(t)); err != nil {
			t.Fatal(err)
		}
		f.restart(t)
		if count, err := f.service.RecoverCreateIntents(ctx, 10); err != nil || count != 1 {
			t.Fatalf("closed intent recovery: %d %v", count, err)
		}
		value, replay, err := f.service.Create(ctx, f.scope, f.key, f.request(payment.MethodRazorpay))
		if err != nil || !replay || value.Status != StatusCancelled || value.Payment.Status != payment.StatusRefundSubmitted || f.provider.refunds.Load() != 1 {
			t.Fatalf("closed intent revived: %+v %t %v", value, replay, err)
		}
	})
	t.Run("frozen-policy-cancellation-after-current-policy-change", func(t *testing.T) {
		f := newBookingCreateFixture(t, pool)
		value, _, err := f.service.Create(ctx, f.scope, f.key, f.request(payment.MethodWallet))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = pool.Exec(ctx, `UPDATE booking.policies SET cancellation_cutoff_seconds=100000,maximum_free_reschedules=0 WHERE tenant_id=$1`, f.scope.TenantID); err != nil {
			t.Fatal(err)
		}
		f.restart(t)
		cancelled, _, err := f.service.Cancel(f.scope, "frozen-policy-cancel-after-purchase", value.ID, value.Revision, "Original cancellation terms apply")
		if err != nil || cancelled.Status != StatusCancelled || cancelled.Payment.Status != payment.StatusRefunded {
			t.Fatalf("later policy blocked original cancellation: %+v %v", cancelled, err)
		}
		f.assertMoney(t, 1, 1, 1000)
	})
	t.Run("frozen-policy-reschedules-and-original-quantity-cap", func(t *testing.T) {
		f := newBookingCreateFixture(t, pool)
		value, _, err := f.service.Create(ctx, f.scope, f.key, f.request(payment.MethodWallet))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = pool.Exec(ctx, `UPDATE booking.policies SET cancellation_cutoff_seconds=100000,maximum_free_reschedules=0 WHERE tenant_id=$1`, f.scope.TenantID); err != nil {
			t.Fatal(err)
		}
		for index := 1; index <= 3; index++ {
			slotID := uuid.NewString()
			start := f.clock().Add(time.Duration(25+index*2) * time.Hour)
			if _, err = pool.Exec(ctx, `INSERT INTO booking.slots(id,offering_id,provider_id,starts_at,ends_at,timezone,capacity,buffer_minutes,policy_version,provider_revision) VALUES($1,$2,$3,$4,$5,'Asia/Kolkata',1,15,'policy-v2',1)`, slotID, f.offeringID, value.Offering.ProviderID, start, start.Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			hold, _, err := f.service.Hold(f.scope, "frozen-policy-reschedule-hold-"+strconv.Itoa(index), slotID, "600001")
			if err != nil {
				t.Fatal(err)
			}
			changed, _, err := f.service.Reschedule(f.scope, "frozen-policy-reschedule-"+strconv.Itoa(index), value.ID, value.Revision, RescheduleRequest{HoldID: hold.ID, Reason: "Use original purchased reschedule policy"})
			if index == 3 {
				if !errors.Is(err, ErrPolicyDenied) {
					t.Fatalf("later increased policy exceeded original allowance: %+v %v", changed, err)
				}
				break
			}
			if err != nil || changed.RescheduleCount != index || changed.FreeReschedulesLeft != 2-index {
				t.Fatalf("original reschedule allowance changed: %+v %v", changed, err)
			}
			value = changed
			if _, err = pool.Exec(ctx, `UPDATE booking.policies SET cancellation_cutoff_seconds=0,maximum_free_reschedules=10 WHERE tenant_id=$1`, f.scope.TenantID); err != nil {
				t.Fatal(err)
			}
			f.restart(t)
		}
	})
	t.Run("concurrent-retries-single-source-and-charge", func(t *testing.T) {
		f := newBookingCreateFixture(t, pool)
		var group sync.WaitGroup
		failures := make(chan error, 8)
		for range 8 {
			group.Add(1)
			go func() {
				defer group.Done()
				_, _, err := f.service.Create(ctx, f.scope, f.key, f.request(payment.MethodRazorpay))
				if err != nil && !errors.Is(err, ErrCreationPending) {
					failures <- err
				}
			}()
		}
		group.Wait()
		close(failures)
		for err := range failures {
			t.Fatal(err)
		}
		if f.provider.inits.Load() != 1 {
			t.Fatalf("provider initialized %d times", f.provider.inits.Load())
		}
		f.assertMoney(t, 1, 0, 1000)
		var sources int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM booking.bookings WHERE tenant_id=$1`, f.scope.TenantID).Scan(&sources); err != nil || sources != 1 {
			t.Fatalf("source count %d %v", sources, err)
		}
	})
}

type bookingCreateFixture struct {
	pool                                       *pgxpool.Pool
	scope                                      Scope
	key, holdID, slotID, offeringID, addressID string
	holdQuoteFingerprint                       string
	service                                    *PostgresService
	payments                                   *payment.PostgresService
	points                                     *wallet.PostgresService
	provider                                   *bookingCreateProvider
	secret                                     []byte
	now                                        atomic.Int64
}

func newBookingCreateFixture(t *testing.T, pool *pgxpool.Pool) *bookingCreateFixture {
	t.Helper()
	f := &bookingCreateFixture{pool: pool, scope: Scope{TenantID: uuid.NewString(), Country: "IN", CustomerID: uuid.NewString()}, key: "booking-create-fixture-" + uuid.NewString(), slotID: uuid.NewString(), offeringID: uuid.NewString(), addressID: uuid.NewString(), provider: &bookingCreateProvider{}, secret: []byte("synthetic-booking-create-secret-32-bytes")}
	f.now.Store(time.Now().UTC().UnixNano())
	f.restart(t)
	ctx := t.Context()
	providerID := uuid.NewString()
	_, err := pool.Exec(ctx, `INSERT INTO booking.offerings(id,tenant_id,country,provider_id,category_id,name,summary,duration_minutes,price_minor,advance_minor,currency,payment_mode,cancellation_policy_ref,reschedule_policy_ref,active,revision,created_at,updated_at,provider_name) VALUES($1,$2,'IN',$3,$4,'Fixture repair','Synthetic private appointment',60,50000,10000,'INR','FULL','cancel-v1','reschedule-v1',true,1,$5,$5,'Fixture provider')`, f.offeringID, f.scope.TenantID, providerID, uuid.NewString(), f.clock())
	if err != nil {
		t.Fatal(err)
	}
	_, err = pool.Exec(ctx, `INSERT INTO booking.service_zones VALUES($1,'600001');`, f.offeringID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = pool.Exec(ctx, `INSERT INTO booking.slots(id,offering_id,provider_id,starts_at,ends_at,timezone,capacity,buffer_minutes,policy_version,provider_revision) VALUES($1,$2,$3,$4,$5,'Asia/Kolkata',1,15,'policy-v1',1)`, f.slotID, f.offeringID, providerID, f.clock().Add(24*time.Hour), f.clock().Add(25*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	_, err = pool.Exec(ctx, `INSERT INTO booking.policies VALUES($1,'IN','policy-v1',600,3600,2,86400,172800,100,$2)`, f.scope.TenantID, f.clock())
	if err != nil {
		t.Fatal(err)
	}
	_, err = pool.Exec(ctx, `INSERT INTO commerce.customer_addresses(id,tenant_id,country,customer_identity_id,label,line1,line2,postal_code,locality,revision,created_at,updated_at) VALUES($1,$2,'IN',$3,'Home','42 Service Lane','','600001','Chennai',1,$4,$4)`, f.addressID, f.scope.TenantID, f.scope.CustomerID, f.clock())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = f.points.Credit(wallet.Scope{TenantID: f.scope.TenantID, Country: "IN", CustomerID: f.scope.CustomerID}, "booking-fixture-points-0001", "FIXTURE", "synthetic-points", 1000, f.clock().Add(48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	hold, _, err := f.service.Hold(f.scope, "booking-fixture-hold-"+uuid.NewString(), f.slotID, "600001")
	if err != nil {
		t.Fatal(err)
	}
	f.holdID = hold.ID
	if hold.PriceQuote != nil {
		f.holdQuoteFingerprint = hold.PriceQuote.Fingerprint
	}
	return f
}
func (f *bookingCreateFixture) clock() time.Time        { return time.Unix(0, f.now.Load()).UTC() }
func (f *bookingCreateFixture) advance(d time.Duration) { f.now.Add(int64(d)) }
func (f *bookingCreateFixture) restart(t *testing.T) {
	t.Helper()
	var err error
	f.payments, err = payment.NewPostgresService(f.pool, f.clock, map[payment.Method][]byte{payment.MethodRazorpay: f.secret}, map[payment.Method]payment.ProviderInitializer{payment.MethodRazorpay: f.provider})
	if err != nil {
		t.Fatal(err)
	}
	f.points, err = wallet.NewPostgresService(f.pool, f.clock, wallet.RewardPolicy{}, wallet.Program{})
	if err != nil {
		t.Fatal(err)
	}
	f.service, err = NewPostgresService(f.pool, f.payments, f.points, f.clock, []byte("booking-otp-test-key-32-bytes!!!"))
	if err != nil {
		t.Fatal(err)
	}
	if err = f.payments.SetWalletRefundAuthority(f.points); err != nil {
		t.Fatal(err)
	}
	f.service.SetPayerResolver(func(context.Context, Scope) (payment.Payer, error) {
		return payment.Payer{Email: "owned@example.test"}, nil
	})
}
func (f *bookingCreateFixture) request(method payment.Method) CreateBookingRequest {
	return CreateBookingRequest{HoldID: f.holdID, AddressID: f.addressID, PaymentMethod: method, HoldQuoteFingerprint: f.holdQuoteFingerprint}
}
func (f *bookingCreateFixture) assertMoney(t *testing.T, payments, debits int, balance int64) {
	t.Helper()
	var p, d int
	err := f.pool.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM payment.payments WHERE tenant_id=$1),(SELECT count(*) FROM wallet.ledger_entries WHERE tenant_id=$1 AND entry_type='DEBIT')`, f.scope.TenantID).Scan(&p, &d)
	account, e := f.points.Account(wallet.Scope{TenantID: f.scope.TenantID, Country: "IN", CustomerID: f.scope.CustomerID})
	if err != nil || e != nil || p != payments || d != debits || account.Balance != balance || !wallet.Verify(account) {
		t.Fatalf("money p=%d d=%d balance=%d want %d/%d/%d err=%v/%v", p, d, account.Balance, payments, debits, balance, err, e)
	}
}
func (f *bookingCreateFixture) currentPayment(t *testing.T) payment.Payment {
	t.Helper()
	key := createEffectKey(createIntent{ID: bookingUUID("booking", scopeKey(f.scope)+":"+f.key)}, "payment")
	value, found, err := f.payments.FindPaymentByCommand(t.Context(), payment.Scope{TenantID: f.scope.TenantID, Country: "IN", CustomerID: f.scope.CustomerID}, key)
	if err != nil || !found {
		t.Fatalf("lost payment not discoverable: %v %v", found, err)
	}
	return value
}
func (f *bookingCreateFixture) capture(t *testing.T, value payment.Payment) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"event": "payment.captured", "payload": map[string]any{"payment": map[string]any{"entity": map[string]any{"id": "pay_booking_" + value.ID, "order_id": value.ProviderReference, "amount": value.Amount.AmountMinor, "currency": value.Amount.Currency, "status": "captured", "notes": map[string]any{"planext4u_payment_id": value.ID}}}}})
	if _, _, err := f.payments.HandleProviderWebhook(payment.MethodRazorpay, payment.Sign(f.secret, body), "capture-booking-"+value.ID, body); err != nil {
		t.Fatal(err)
	}
}

type bookingCreateProvider struct{ inits, refunds atomic.Int64 }

func (p *bookingCreateProvider) Initialize(_ context.Context, v payment.ProviderInitialization) (payment.ProviderSession, error) {
	p.inits.Add(1)
	return payment.ProviderSession{ProviderReference: "order_booking_" + v.PaymentID, ClientHandoff: payment.ClientHandoff{Type: "RAZORPAY_CHECKOUT", PublicKey: "rzp_test_booking", ProviderOrderID: "order_booking_" + v.PaymentID}}, nil
}
func (p *bookingCreateProvider) Refund(_ context.Context, v payment.ProviderRefundRequest) (payment.ProviderRefundSubmission, error) {
	p.refunds.Add(1)
	return payment.ProviderRefundSubmission{ProviderRefundReference: "refund_booking_" + v.PaymentID, Status: payment.StatusRefundSubmitted}, nil
}

type lostBookingDebit struct {
	*wallet.PostgresService
	failed bool
}

func (w *lostBookingDebit) Redeem(scope wallet.Scope, key, ref string, points int64) (wallet.LedgerEntry, bool, error) {
	v, r, e := w.PostgresService.Redeem(scope, key, ref, points)
	if e == nil && !w.failed {
		w.failed = true
		return wallet.LedgerEntry{}, false, errors.New("lost wallet ACK")
	}
	return v, r, e
}

func failBookingCreateWrite(t *testing.T, pool *pgxpool.Pool, table, condition string) func() {
	t.Helper()
	statement := fmt.Sprintf(`CREATE OR REPLACE FUNCTION booking.fail_creation_test() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF %s THEN RAISE EXCEPTION 'synthetic source commit failure'; END IF; RETURN NEW; END $$; CREATE TRIGGER fail_creation_test BEFORE INSERT OR UPDATE ON booking.%s FOR EACH ROW EXECUTE FUNCTION booking.fail_creation_test()`, condition, table)
	if _, err := pool.Exec(t.Context(), statement); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	drop := func() {
		once.Do(func() {
			if _, err := pool.Exec(context.Background(), fmt.Sprintf(`DROP TRIGGER fail_creation_test ON booking.%s; DROP FUNCTION booking.fail_creation_test()`, table)); err != nil {
				t.Fatal(err)
			}
		})
	}
	t.Cleanup(drop)
	return drop
}

type failedBookingRefund struct{ *payment.PostgresService }

func (p *failedBookingRefund) RequestRefundOnce(context.Context, payment.Scope, string, payment.Money, string) (payment.Payment, error) {
	return payment.Payment{}, payment.ErrProviderUnavailable
}

func (p *failedBookingRefund) FinalizeWalletRefund(context.Context, payment.Scope, string, string, payment.Money) (payment.Payment, error) {
	return payment.Payment{}, payment.ErrProviderUnavailable
}
