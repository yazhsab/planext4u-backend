//go:build integration

package food

import (
	"context"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/participantguard"
	pay "github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
	"testing"
	"time"
)

func TestPostgresFoodNewActivityBlocksDeletedRecipientsBeforeEffectsAndPreservesOriginalIntent(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "FOOD_NEW_ACTIVITY_DATABASE_TEST_URL")
	seedPostgresFood(t, ctx, root, time.Now().UTC())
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
	owner := rolePool("planext4u_food_runtime")
	payments := rolePool("planext4u_payment_runtime")
	points := rolePool("planext4u_wallet_runtime")
	setup := func() *foodPlaceFixture {
		f := newFoodPlaceFixture(t, root)
		for _, id := range []string{f.actor.Subject, foodOwnerOne} {
			if _, e := root.Exec(ctx, `INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at)VALUES($1,$2,'fixture',$1,$3)ON CONFLICT(id)DO NOTHING`, id, f.actor.TenantID, f.clock()); e != nil {
				t.Fatal(e)
			}
		}
		f.payments, _ = pay.NewPostgresService(payments, f.clock, map[pay.Method][]byte{pay.MethodRazorpay: f.secret}, map[pay.Method]pay.ProviderInitializer{pay.MethodRazorpay: f.provider})
		f.points, _ = wallet.NewPostgresService(points, f.clock, wallet.RewardPolicy{}, wallet.Program{})
		f.service, _ = NewPostgresService(owner, f.payments, f.points, f.clock)
		f.service.SetPayerResolver(func(context.Context, Actor) (pay.Payer, error) {
			return pay.Payer{Email: "synthetic-food@example.test"}, nil
		})
		if e := f.service.EnableNewActivity(ctx); e != nil {
			t.Fatal(e)
		}
		return f
	}
	f := setup()
	request := f.request("RAZORPAY")
	order, _, e := f.service.CreateOrder(f.actor, f.key, request)
	if e != nil {
		t.Fatal(e)
	}
	f.assertMoney(t, 1, 0, 1000)
	id := uuid.NewString()
	if _, e = root.Exec(ctx, `INSERT INTO identity.account_deletion_requests(id,identity_id,status,requested_at,effective_at)VALUES($1,$2,'SCHEDULED',clock_timestamp()-interval '1 hour',clock_timestamp()-interval '1 second')`, id, foodOwnerOne); e != nil {
		t.Fatal(e)
	}
	original, replay, e := f.service.CreateOrder(f.actor, f.key, request)
	if e != nil || !replay || original.ID != order.ID {
		t.Fatal("original intent was invalidated", replay, e)
	}
	f.assertMoney(t, 1, 0, 1000)
	g := setup()
	if e := g.service.SetParticipantAuthority(participantguard.Authorize); e != nil {
		t.Fatal(e)
	}
	if _, _, e = g.service.CreateOrder(g.actor, g.key, g.request("RAZORPAY")); !errors.Is(e, ErrForbidden) {
		t.Fatal("deleted restaurant accepted new funds", e)
	}
	g.assertMoney(t, 0, 0, 1000)
}
