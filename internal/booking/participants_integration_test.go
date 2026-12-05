//go:build integration

package booking

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/participantguard"
	"github.com/yazhsab/planext4u-backend/internal/payment"
)

func TestPostgresBookingParticipantLifecycleBeforeMoney(t *testing.T) {
	raw := os.Getenv("BOOKING_PARTICIPANT_DATABASE_TEST_URL")
	if raw == "" {
		t.Skip("BOOKING_PARTICIPANT_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	p, e := pgxpool.New(ctx, raw)
	if e != nil {
		t.Fatal(e)
	}
	defer p.Close()
	all, e := migrations.Discover("../../migrations")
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
	f := newBookingCreateFixture(t, p)
	var provider string
	if e = p.QueryRow(ctx, `SELECT provider_id::text FROM booking.offerings WHERE id=$1`, f.offeringID).Scan(&provider); e != nil {
		t.Fatal(e)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, e := p.Exec(ctx, q, args...); e != nil {
			t.Fatal(e)
		}
	}
	for _, subject := range []string{f.scope.CustomerID, provider} {
		exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'fixture',$1,$3)`, subject, f.scope.TenantID, f.clock())
	}
	exec(`INSERT INTO identity.participant_profiles(tenant_id,country,identity_id,roles,primary_role,status,revision,enrolled_at,status_changed_at,updated_at) VALUES($1,'IN',$2,ARRAY['RETAILER_OWNER'],'RETAILER_OWNER','REGISTERED',1,$3,$3,$3)`, f.scope.TenantID, provider, f.clock())
	if e = participantguard.Ready(ctx, p); e != nil {
		t.Fatal(e)
	}
	if e = f.service.SetParticipantAuthority(participantguard.Authorize); e != nil {
		t.Fatal(e)
	}
	if _, _, e = f.service.Create(ctx, f.scope, f.key, f.request(payment.MethodRazorpay)); !errors.Is(e, ErrForbidden) {
		t.Fatalf("registered provider: %v", e)
	}
	f.assertMoney(t, 0, 0, 1000)
	exec(`UPDATE identity.participant_profiles SET status='ONLINE' WHERE tenant_id=$1 AND country='IN' AND identity_id=$2`, f.scope.TenantID, provider)
	booking, _, e := f.service.Create(ctx, f.scope, f.key, f.request(payment.MethodRazorpay))
	if e != nil {
		t.Fatal(e)
	}
	f.assertMoney(t, 1, 0, 1000)
	exec(`UPDATE identity.participant_profiles SET status='REJECTED' WHERE tenant_id=$1 AND country='IN' AND identity_id=$2`, f.scope.TenantID, provider)
	replay, replayed, e := f.service.Create(ctx, f.scope, f.key, f.request(payment.MethodRazorpay))
	if e != nil || !replayed || replay.ID != booking.ID {
		t.Fatalf("historical authorization changed: %v", e)
	}
	f.assertMoney(t, 1, 0, 1000)
	g := newBookingCreateFixture(t, p)
	var providerTwo string
	p.QueryRow(ctx, `SELECT provider_id::text FROM booking.offerings WHERE id=$1`, g.offeringID).Scan(&providerTwo)
	for _, subject := range []string{g.scope.CustomerID, providerTwo} {
		exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'fixture',$1,$3)`, subject, g.scope.TenantID, g.clock())
	}
	exec(`UPDATE identity.identities SET disabled_at=$2 WHERE id=$1`, g.scope.CustomerID, g.clock())
	g.service.SetParticipantAuthority(participantguard.Authorize)
	if _, _, e = g.service.Create(ctx, g.scope, g.key, g.request(payment.MethodRazorpay)); !errors.Is(e, ErrForbidden) {
		t.Fatalf("disabled customer: %v", e)
	}
	g.assertMoney(t, 0, 0, 1000)
}
