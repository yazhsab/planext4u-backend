//go:build integration

package booking

import (
	"context"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
	"testing"
)

func TestPostgresBookingNewActivityBlocksDeletedProviderBeforeEffectsAndPreservesOriginalIntent(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "BOOKING_NEW_ACTIVITY_DATABASE_TEST_URL")
	rolePool := func(role string) *pgxpool.Pool {
		p := integrationfixture.RuntimePool(t, ctx, root, role)
		cfg := p.Config()
		cfg.MaxConns = 1
		r, e := pgxpool.NewWithConfig(ctx, cfg)
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(r.Close)
		return r
	}
	owner, payments, points := rolePool("planext4u_booking_runtime"), rolePool("planext4u_payment_runtime"), rolePool("planext4u_wallet_runtime")
	setup := func() (*bookingCreateFixture, string) {
		f := newBookingCreateFixture(t, root)
		var provider string
		if e := root.QueryRow(ctx, `SELECT provider_id::text FROM booking.offerings WHERE id=$1`, f.offeringID).Scan(&provider); e != nil {
			t.Fatal(e)
		}
		for _, id := range []string{f.scope.CustomerID, provider} {
			if _, e := root.Exec(ctx, `INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at)VALUES($1,$2,'fixture',$1,$3)`, id, f.scope.TenantID, f.clock()); e != nil {
				t.Fatal(e)
			}
		}
		f.payments, _ = payment.NewPostgresService(payments, f.clock, map[payment.Method][]byte{payment.MethodRazorpay: f.secret}, map[payment.Method]payment.ProviderInitializer{payment.MethodRazorpay: f.provider})
		f.points, _ = wallet.NewPostgresService(points, f.clock, wallet.RewardPolicy{}, wallet.Program{})
		f.service, _ = NewPostgresService(owner, f.payments, f.points, f.clock, []byte("booking-otp-test-key-32-bytes!!!"))
		f.service.SetPayerResolver(func(context.Context, Scope) (payment.Payer, error) {
			return payment.Payer{Email: "synthetic-booking@example.test"}, nil
		})
		if e := f.service.EnableNewActivity(ctx); e != nil {
			t.Fatal(e)
		}
		return f, provider
	}
	f, provider := setup()
	request := f.request(payment.MethodRazorpay)
	original, _, e := f.service.Create(ctx, f.scope, f.key, request)
	if e != nil {
		t.Fatal(e)
	}
	f.assertMoney(t, 1, 0, 1000)
	if _, e = root.Exec(ctx, `INSERT INTO identity.account_deletion_requests(id,identity_id,status,requested_at,effective_at)VALUES($1,$2,'SCHEDULED',clock_timestamp()-interval '1 hour',clock_timestamp()-interval '1 second')`, uuid.NewString(), provider); e != nil {
		t.Fatal(e)
	}
	replay, replayed, e := f.service.Create(ctx, f.scope, f.key, request)
	if e != nil || !replayed || replay.ID != original.ID {
		t.Fatal("old authorized booking changed", replayed, e)
	}
	f.assertMoney(t, 1, 0, 1000)
	g, other := setup()
	if _, e = root.Exec(ctx, `INSERT INTO identity.account_deletion_requests(id,identity_id,status,requested_at,effective_at)VALUES($1,$2,'COMPLETED',clock_timestamp()-interval '1 hour',clock_timestamp()+interval '1 hour')`, uuid.NewString(), other); e != nil {
		t.Fatal(e)
	}
	if _, _, e = g.service.Create(ctx, g.scope, g.key, g.request(payment.MethodRazorpay)); !errors.Is(e, ErrForbidden) {
		t.Fatal("completed deletion provider accepted new payment", e)
	}
	g.assertMoney(t, 0, 0, 1000)
}
