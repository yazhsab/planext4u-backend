//go:build integration

package checkout

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

func TestPostgresRefillIntentRecoversPaymentAndCreditWithoutChangingPurchasedTerms(t *testing.T) {
	dsn := os.Getenv("CHECKOUT_REFILL_INTENT_DATABASE_TEST_URL")
	if dsn == "" {
		t.Skip("CHECKOUT_REFILL_INTENT_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	connection, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	migrationRoot := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if migrationRoot == "" {
		migrationRoot = "../../migrations"
	}
	catalogue, err := migrations.Discover(migrationRoot)
	if err != nil {
		t.Fatal(err)
	}
	runner, _ := migrations.NewRunner(connection.Conn())
	if err = runner.Up(ctx, catalogue, "all"); err != nil {
		t.Fatal(err)
	}
	connection.Release()
	offer := wallet.RefillOffer{ID: "refill-frozen-001", Country: "IN", Points: 100, BonusPoints: 5, Price: wallet.Money{AmountMinor: 5000, Currency: "INR"}, PaymentMethods: []string{"RAZORPAY"}, ExpiresAfter: 10 * 24 * time.Hour}
	for _, stage := range []string{"persist", "payment-ack", "link", "link-ack", "credit-ack", "finish", "expired"} {
		t.Run(stage, func(t *testing.T) {
			f := newPGPlaceFixture(t, pool)
			f.points, err = wallet.NewPostgresService(pool, f.clock, wallet.RewardPolicy{}, wallet.Program{RefillOffers: []wallet.RefillOffer{offer}})
			if err != nil {
				t.Fatal(err)
			}
			f.service.deps.Wallet = f.points
			key := strings.Repeat("r", 128)
			fault := &refillFaultStore{PostgresStore: f.store, stage: stage}
			f.service.store = fault
			if stage == "payment-ack" {
				f.service.deps.Payment = &refillFaultPayment{PostgresService: f.payments}
			}
			if stage == "credit-ack" {
				f.service.deps.Wallet = &refillFaultWallet{PostgresService: f.points}
			}
			if stage == "expired" {
				fault.stage = "persist-ack"
			}
			_, _, err := f.service.CreateWalletRefill(ctx, f.scope, key, offer.ID, payment.MethodRazorpay)
			if stage == "credit-ack" {
				// The payment exists but is not captured yet; the source receipt is
				// durable before the real signed capture reaches the credit step.
				if err != nil {
					t.Fatal(err)
				}
				intent, _, _ := f.store.loadRefillIntent(ctx, f.scope, key, refillFingerprint(offer.ID, payment.MethodRazorpay))
				paid, _, _ := f.payments.FindPaymentByCommand(ctx, paymentScope(f.scope), refillPaymentKey(intent))
				f.capture(t, paid)
				if _, _, err = f.service.FinalizeProviderWalletRefill(paid.ID); err == nil {
					t.Fatal("lost credit acknowledgement not injected")
				}
			} else if err == nil {
				t.Fatalf("lost %s acknowledgement not injected", stage)
			}
			if stage == "persist" {
				if f.provider.initializations.Load() != 0 {
					t.Fatal("provider called before authorization persisted")
				}
				return
			}
			intent, found, err := f.store.loadRefillIntent(ctx, f.scope, key, refillFingerprint(offer.ID, payment.MethodRazorpay))
			if err != nil || !found {
				t.Fatalf("intent missing %v", err)
			}
			if stage == "expired" {
				f.advance(time.Hour)
				f.restart(t)
				if count, err := f.service.RecoverRefillIntents(ctx, 10); err != nil || count != 1 {
					t.Fatalf("expiry %d %v", count, err)
				}
				if f.provider.initializations.Load() != 0 {
					t.Fatal("new charge created after authorization expiry")
				}
				if _, _, err = f.service.CreateWalletRefill(ctx, f.scope, key, offer.ID, payment.MethodRazorpay); !errors.Is(err, ErrPlacementCancelled) {
					t.Fatalf("cancelled authorization revived %v", err)
				}
				return
			}
			paid, found, err := f.payments.FindPaymentByCommand(ctx, paymentScope(f.scope), refillPaymentKey(intent))
			if err != nil || !found {
				t.Fatalf("actual payment missing %v", err)
			}
			if stage != "credit-ack" {
				f.capture(t, paid)
			}
			// Restart with no current refill offers: only the purchased immutable
			// terms may supply the points and lifetime for this actual payment.
			f.advance(time.Hour)
			f.restart(t)
			if _, err = f.service.RecoverRefillIntents(ctx, 10); err != nil {
				t.Fatal(err)
			}
			if err = f.service.ApplyProviderOutcome(ctx, "refill-recovery-test", mustRefillPayment(t, f, paid.ID)); err != nil {
				t.Fatal(err)
			}
			entry, replay, err := f.service.FinalizeProviderWalletRefill(paid.ID)
			if err != nil || !replay || entry.DeltaPoints != 105 || entry.OriginalExpiryAt == nil {
				t.Fatalf("purchased credit %+v replay=%v %v", entry, replay, err)
			}
			expiry := *entry.OriginalExpiryAt
			if expiry.Sub(entry.CreatedAt) != offer.ExpiresAfter {
				t.Fatalf("purchased expiry changed: %v", expiry.Sub(entry.CreatedAt))
			}
			if _, _, err = f.service.CreateWalletRefill(ctx, f.scope, key, "different-refill-001", payment.MethodRazorpay); !errors.Is(err, ErrIdempotencyConflict) {
				t.Fatalf("changed replay %v", err)
			}
			if f.provider.initializations.Load() != 1 {
				t.Fatalf("provider duplicated %d", f.provider.initializations.Load())
			}
			f.advance(12 * 24 * time.Hour)
			again, replay, err := f.service.FinalizeProviderWalletRefill(paid.ID)
			if err != nil || !replay || again.ID != entry.ID || !again.OriginalExpiryAt.Equal(expiry) {
				t.Fatalf("expired receipt recreated %+v %v", again, err)
			}
			var count int
			if err = pool.QueryRow(ctx, `SELECT count(*) FROM wallet.ledger_entries WHERE tenant_id=$1 AND category='WALLET_REFILL'`, f.scope.TenantID).Scan(&count); err != nil || count != 1 {
				t.Fatalf("duplicate point credits %d %v", count, err)
			}
		})
	}
}

func mustRefillPayment(t *testing.T, f *pgPlaceFixture, id string) payment.Payment {
	t.Helper()
	value, err := f.payments.Get(paymentScope(f.scope), id)
	if err != nil {
		t.Fatal(err)
	}
	return value
}

type refillFaultStore struct {
	*PostgresStore
	stage string
	fired bool
}

func (s *refillFaultStore) createRefillIntent(ctx context.Context, value refillIntent) (refillIntent, bool, error) {
	if s.stage == "persist" {
		return refillIntent{}, false, errors.New("synthetic persistence unavailable")
	}
	v, r, e := s.PostgresStore.createRefillIntent(ctx, value)
	if s.stage == "persist-ack" && !s.fired {
		s.fired = true
		return refillIntent{}, false, errors.New("synthetic authorization acknowledgement lost")
	}
	return v, r, e
}
func (s *refillFaultStore) SaveRefill(scope Scope, key, fingerprint string, value WalletRefillResult, process refillProcess) (WalletRefillResult, bool, error) {
	if s.stage == "link" && !s.fired {
		s.fired = true
		return WalletRefillResult{}, false, errors.New("synthetic source write failed")
	}
	v, r, e := s.PostgresStore.SaveRefill(scope, key, fingerprint, value, process)
	if s.stage == "link-ack" && !s.fired {
		s.fired = true
		return WalletRefillResult{}, false, errors.New("synthetic source acknowledgement lost")
	}
	return v, r, e
}
func (s *refillFaultStore) finishRefillIntent(ctx context.Context, value refillIntent, state string) error {
	if s.stage == "finish" && !s.fired {
		s.fired = true
		return errors.New("synthetic finish acknowledgement lost")
	}
	return s.PostgresStore.finishRefillIntent(ctx, value, state)
}

type refillFaultPayment struct {
	*payment.PostgresService
	fired bool
}

func (p *refillFaultPayment) CreateWithPayer(ctx context.Context, scope payment.Scope, key, reference string, method payment.Method, amount payment.Money, payer payment.Payer) (payment.Payment, bool, error) {
	v, r, e := p.PostgresService.CreateWithPayer(ctx, scope, key, reference, method, amount, payer)
	if !p.fired {
		p.fired = true
		return payment.Payment{}, false, errors.New("synthetic payment acknowledgement lost")
	}
	return v, r, e
}

type refillFaultWallet struct {
	*wallet.PostgresService
	fired bool
}

func (w *refillFaultWallet) Credit(scope wallet.Scope, key, category, source string, points int64, expiry time.Time) (wallet.LedgerEntry, bool, error) {
	v, r, e := w.PostgresService.Credit(scope, key, category, source, points, expiry)
	if category == "WALLET_REFILL" && !w.fired {
		w.fired = true
		return wallet.LedgerEntry{}, false, errors.New("synthetic point acknowledgement lost")
	}
	return v, r, e
}

func (p *refillFaultPayment) CreateWithPayerBefore(ctx context.Context, scope payment.Scope, key, reference string, method payment.Method, amount payment.Money, payer payment.Payer, expires time.Time) (payment.Payment, bool, error) {
	v, r, e := p.PostgresService.CreateWithPayerBefore(ctx, scope, key, reference, method, amount, payer, expires)
	if !p.fired {
		p.fired = true
		return payment.Payment{}, false, errors.New("synthetic payment acknowledgement lost")
	}
	return v, r, e
}
