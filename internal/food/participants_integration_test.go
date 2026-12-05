//go:build integration

package food

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/participantguard"
)

func TestPostgresFoodParticipantLifecycleBeforeMoney(t *testing.T) {
	raw := os.Getenv("FOOD_PARTICIPANT_DATABASE_TEST_URL")
	if raw == "" {
		t.Skip("FOOD_PARTICIPANT_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	p, e := pgxpool.New(ctx, raw)
	if e != nil {
		t.Fatal(e)
	}
	defer p.Close()
	migrationRoot := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if migrationRoot == "" {
		migrationRoot = "../../migrations"
	}
	all, e := migrations.Discover(migrationRoot)
	if e != nil {
		t.Fatal(e)
	}
	conn, e := p.Acquire(ctx)
	if e != nil {
		t.Fatal(e)
	}
	r, _ := migrations.NewRunner(conn.Conn())
	e = r.Up(ctx, all, "all")
	conn.Release()
	if e != nil {
		t.Fatal(e)
	}
	seedPostgresFood(t, ctx, p, time.Now().UTC())
	f := newFoodPlaceFixture(t, p)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, e := p.Exec(ctx, q, args...); e != nil {
			t.Fatal(e)
		}
	}
	for _, subject := range []string{f.actor.Subject, foodOwnerOne} {
		exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'fixture',$1,$3)`, subject, foodTenantOne, f.clock())
	}
	exec(`INSERT INTO identity.participant_profiles(tenant_id,country,identity_id,roles,primary_role,status,revision,enrolled_at,status_changed_at,updated_at) VALUES($1,'IN',$2,ARRAY['RETAILER_OWNER'],'RETAILER_OWNER','REGISTERED',1,$3,$3,$3)`, foodTenantOne, f.actor.Subject, f.clock())
	if e = participantguard.Ready(ctx, p); e != nil {
		t.Fatal(e)
	}
	if e = f.service.SetParticipantAuthority(participantguard.Authorize); e != nil {
		t.Fatal(e)
	}
	if _, _, e = f.service.CreateOrder(f.actor, f.key, f.request("RAZORPAY")); !errors.Is(e, ErrForbidden) {
		t.Fatalf("registered customer: %v", e)
	}
	f.assertMoney(t, 0, 0, 1000)
	exec(`UPDATE identity.participant_profiles SET status='ONLINE' WHERE tenant_id=$1 AND country='IN' AND identity_id=$2`, foodTenantOne, f.actor.Subject)
	order, _, e := f.service.CreateOrder(f.actor, f.key, f.request("RAZORPAY"))
	if e != nil {
		t.Fatal(e)
	}
	f.assertMoney(t, 1, 0, 1000)
	exec(`UPDATE identity.participant_profiles SET status='REJECTED' WHERE tenant_id=$1 AND country='IN' AND identity_id=$2`, foodTenantOne, f.actor.Subject)
	replay, replayed, e := f.service.CreateOrder(f.actor, f.key, f.request("RAZORPAY"))
	if e != nil || !replayed || replay.ID != order.ID {
		t.Fatalf("historical authorization changed: %v", e)
	}
	f.assertMoney(t, 1, 0, 1000)
	g := newFoodPlaceFixture(t, p)
	exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'fixture',$1,$3)`, g.actor.Subject, foodTenantOne, g.clock())
	g.service.SetParticipantAuthority(participantguard.Authorize)
	exec(`INSERT INTO identity.participant_profiles(tenant_id,country,identity_id,roles,primary_role,status,revision,enrolled_at,status_changed_at,updated_at) VALUES($1,'IN',$2,ARRAY['RETAILER_OWNER'],'RETAILER_OWNER','REJECTED',1,$3,$3,$3)`, foodTenantOne, foodOwnerOne, g.clock())
	if _, _, e = g.service.CreateOrder(g.actor, g.key, g.request("RAZORPAY")); !errors.Is(e, ErrForbidden) {
		t.Fatalf("rejected restaurant recipient: %v", e)
	}
	g.assertMoney(t, 0, 0, 1000)
}
