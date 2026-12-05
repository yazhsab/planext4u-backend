package wallet

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestPointPurchaseConsentKeepsOriginalDeadlineAcrossReplay(t *testing.T) {
	t.Parallel()
	clock := newWalletClock()
	s, _ := NewService(clock.Now, RewardPolicy{})
	scope := walletScope()
	_, _, err := s.Credit(scope, "point-consent-credit", "TEST", "funded-points", 100, clock.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	expiry := clock.Now().Add(time.Minute + 123*time.Nanosecond)
	debit, replay, err := s.RedeemBefore(context.Background(), scope, "point-consent-command", "original-purchase", 30, expiry)
	if err != nil || replay || debit.DeltaPoints != -30 {
		t.Fatalf("first debit=%#v replay=%t err=%v", debit, replay, err)
	}
	clock.Advance(2 * time.Minute)
	recovered, replay, err := s.RedeemBefore(context.Background(), scope, "point-consent-command", "original-purchase", 30, expiry.UTC().Truncate(time.Microsecond))
	if err != nil || !replay || recovered.ID != debit.ID {
		t.Fatalf("lost acknowledgement recovery=%#v replay=%t err=%v", recovered, replay, err)
	}
	if _, _, err := s.RedeemBefore(context.Background(), scope, "point-consent-command", "original-purchase", 30, expiry.Add(time.Hour)); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatal("changed consent deadline accepted", err)
	}
	if _, _, err := s.Redeem(scope, "point-consent-command", "original-purchase", 30); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatal("deadline-aware debit downgraded to legacy", err)
	}
	if _, _, err := s.RedeemBefore(context.Background(), scope, "point-consent-new-command", "original-purchase", 30, expiry); !errors.Is(err, ErrConsentExpired) {
		t.Fatal("new debit after consent expiry", err)
	}
	a, _ := s.Account(scope)
	if a.Balance != 70 || len(a.Entries) != 2 {
		t.Fatal("expired or changed retries changed funds", a)
	}
}

func TestPointPurchaseRejectsExpiredAndCancelledFirstAuthorization(t *testing.T) {
	t.Parallel()
	clock := newWalletClock()
	s, _ := NewService(clock.Now, RewardPolicy{})
	scope := walletScope()
	_, _, _ = s.Credit(scope, "expired-points-credit", "TEST", "original-credit", 100, clock.Now().Add(time.Hour))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := s.RedeemBefore(ctx, scope, "cancelled-points-purchase", "purchase", 30, clock.Now().Add(time.Hour)); !errors.Is(err, context.Canceled) {
		t.Fatal("cancelled request debited", err)
	}
	for _, expiry := range []time.Time{clock.Now(), clock.Now().Add(-time.Second)} {
		if _, _, err := s.RedeemBefore(context.Background(), scope, "expired-points-purchase", "purchase", 30, expiry); !errors.Is(err, ErrConsentExpired) {
			t.Fatal("expired first debit accepted", err)
		}
	}
	for _, expiry := range []time.Time{{}, time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)} {
		if _, _, err := s.RedeemBefore(context.Background(), scope, "invalid-points-purchase", "purchase", 30, expiry); !errors.Is(err, ErrInvalidRequest) {
			t.Fatal("invalid deadline accepted", err)
		}
	}
	a, _ := s.Account(scope)
	if a.Balance != 100 || len(a.Entries) != 1 {
		t.Fatal("refused authorization changed funds", a)
	}
}
