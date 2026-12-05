//go:build integration

package booking

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/supplierterms"
)

func TestPostgresBookingReviewedHoldPriceRejectsChangedAndMissingConsent(t *testing.T) {
	ctx, pool := integrationfixture.Database(t, "BOOKING_PRICE_CONSENT_DATABASE_TEST_URL")
	f := newBookingCreateFixture(t, pool)
	policy, _ := supplierterms.NewService(pool, f.clock)
	f.service.SetSupplierTermsAuthorizer(policy)
	var provider string
	if err := pool.QueryRow(ctx, `SELECT provider_id::text FROM booking.offerings WHERE id=$1`, f.offeringID).Scan(&provider); err != nil {
		t.Fatal(err)
	}
	for _, fingerprint := range []string{"", strings.Repeat("a", 64)} {
		request := f.request(payment.MethodWallet)
		request.HoldQuoteFingerprint = fingerprint
		if _, _, err := f.service.Create(ctx, f.scope, f.key, request); !errors.Is(err, ErrPriceChanged) {
			t.Fatal("missing/changed customer approval spent points", err)
		}
	}
	for _, change := range []string{"price_minor=60000", "advance_minor=15000", "payment_mode='ADVANCE'", "provider_id='" + uuid.NewString() + "'", "revision=2"} {
		if _, err := pool.Exec(ctx, `UPDATE booking.offerings SET `+change+` WHERE id=$1`, f.offeringID); err != nil {
			t.Fatal(err)
		}
		if _, _, err := f.service.Create(ctx, f.scope, f.key, f.request(payment.MethodWallet)); !errors.Is(err, ErrPriceChanged) {
			t.Fatal("changed offering silently charged original consent", change, err)
		}
		if _, err := pool.Exec(ctx, `UPDATE booking.offerings SET price_minor=50000,advance_minor=10000,payment_mode='FULL',provider_id=$2,revision=1 WHERE id=$1`, f.offeringID, provider); err != nil {
			t.Fatal(err)
		}
	}
	f.assertMoney(t, 0, 0, 1000)
	policy, _, _ = integrationfixture.SupplierAuthority(t, ctx, pool, f.clock, f.scope.TenantID, f.scope.CustomerID, provider, "BOOKING")
	f.service.SetSupplierTermsAuthorizer(policy)
	f.service.wallet = &lostBookingDebit{PostgresService: f.points}
	if _, _, err := f.service.Create(ctx, f.scope, f.key, f.request(payment.MethodWallet)); !errors.Is(err, ErrCreationPending) {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE booking.offerings SET price_minor=60000,revision=2 WHERE id=$1`, f.offeringID); err != nil {
		t.Fatal(err)
	}
	f.restart(t)
	f.service.SetSupplierTermsAuthorizer(policy)
	f.advance(3 * time.Second)
	if n, err := f.service.RecoverCreateIntents(ctx, 10); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	current, replay, err := f.service.Create(ctx, f.scope, f.key, f.request(payment.MethodWallet))
	if err != nil || !replay || current.Price.AmountMinor != 50000 || current.AmountDue.AmountMinor != 50000 {
		t.Fatal("accepted original terms were repriced on recovery", current, replay, err)
	}
	f.assertMoney(t, 1, 1, 500)
	tx, _ := pool.Begin(ctx)
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `SET LOCAL ROLE planext4u_booking_runtime`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `UPDATE booking.hold_price_quotes SET snapshot='{}' WHERE hold_id=$1`, f.holdID); err == nil {
		t.Fatal("runtime rewrote original reviewed price")
	}
}
