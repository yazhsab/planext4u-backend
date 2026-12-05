//go:build integration

package participantguard_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/checkout"
	"github.com/yazhsab/planext4u-backend/internal/commercialgeo"
	"github.com/yazhsab/planext4u-backend/internal/fulfillment"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/participantguard"
	"github.com/yazhsab/planext4u-backend/internal/qcommerce"
)

func TestPostgresNewActivityAuthorityDeniesEffectiveDeletionPreservesHistoricalAuthorityAndPairsExplicitly(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "NEW_ACTIVITY_DATABASE_TEST_URL")
	now := time.Now().UTC().Truncate(time.Microsecond)
	tenant := uuid.NewString()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, e := root.Exec(ctx, q, args...); e != nil {
			t.Fatal(e)
		}
	}
	add := func() string {
		id := uuid.NewString()
		exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at)VALUES($1,$2,'fixture',$1,$3)`, id, tenant, now)
		return id
	}
	active, due, completed, future, cancelled, disabled := add(), add(), add(), add(), add(), add()
	for _, v := range []struct {
		id, status string
		at         time.Time
	}{{due, "SCHEDULED", now.Add(-time.Second)}, {completed, "COMPLETED", now.Add(time.Hour)}, {future, "SCHEDULED", now.Add(time.Hour)}, {cancelled, "CANCELLED", now.Add(-time.Second)}} {
		exec(`INSERT INTO identity.account_deletion_requests(id,identity_id,status,requested_at,effective_at)VALUES($1,$2,$3,$4,$5)`, uuid.NewString(), v.id, v.status, now.Add(-time.Hour), v.at)
	}
	exec(`UPDATE identity.identities SET disabled_at=$2 WHERE id=$1`, disabled, now)
	poolFor := func(role string) *pgxpool.Pool {
		t.Helper()
		cfg := root.Config().Copy()
		cfg.MaxConns = 1
		cfg.ConnConfig.RuntimeParams["application_name"] = "p4u-newactivity-" + uuid.NewString()
		cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
			_, e := c.Exec(ctx, `SET ROLE `+pgx.Identifier{role}.Sanitize())
			return e
		}
		p, e := pgxpool.NewWithConfig(ctx, cfg)
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(p.Close)
		return p
	}
	commercePool := poolFor("planext4u_commerce_runtime")
	waitForLock := func() {
		t.Helper()
		until := time.Now().Add(5 * time.Second)
		for {
			var waiting bool
			if e := root.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database()AND application_name=$1 AND wait_event_type='Lock' AND query LIKE '%pg_advisory_xact_lock_shared%')`, commercePool.Config().ConnConfig.RuntimeParams["application_name"]).Scan(&waiting); e != nil {
				t.Fatal(e)
			}
			if waiting {
				return
			}
			if time.Now().After(until) {
				t.Fatal("no actual activity authorization waiter observed")
			}
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(5 * time.Millisecond):
			}
		}
	}

	t.Run("exact-boolean-only-scoped-authority-under-all-owners", func(t *testing.T) {
		for _, role := range []string{"planext4u_commerce_runtime", "planext4u_food_runtime", "planext4u_booking_runtime", "planext4u_fulfillment_runtime", "planext4u_supply_runtime", "planext4u_transaction_runtime", "planext4u_admin_runtime"} {
			p := poolFor(role)
			if e := participantguard.NewActivityReady(ctx, p); e != nil {
				t.Fatal(role, e)
			}
			for _, v := range []struct {
				id   string
				want bool
			}{{active, true}, {due, false}, {completed, false}, {future, true}, {cancelled, true}, {disabled, false}, {uuid.NewString(), false}} {
				var allowed bool
				e := p.QueryRow(ctx, `SELECT identity.participant_can_start_activity($1,'IN',$2)`, tenant, v.id).Scan(&allowed)
				if e != nil || allowed != v.want {
					t.Fatal(role, v, allowed, e)
				}
			}
		}
		if _, e := commercePool.Exec(ctx, `SELECT * FROM identity.identities LIMIT 0`); e == nil {
			t.Fatal("new activity grants exposed private identity table")
		}
		for _, region := range []string{"IN", "NG"} {
			var historical, next bool
			e := commercePool.QueryRow(ctx, `SELECT identity.participant_is_operational($1,$2,$3),identity.participant_can_start_activity($1,$2,$3)`, tenant, region, due).Scan(&historical, &next)
			if e != nil || !historical || next {
				t.Fatal("due deletion changed historical authority", historical, next, e)
			}
		}
		for _, scope := range []struct{ tenant, country string }{{uuid.NewString(), "IN"}, {tenant, "bad"}, {tenant, ""}} {
			var allowed bool
			e := commercePool.QueryRow(ctx, `SELECT identity.participant_can_start_activity($1,$2,$3)`, scope.tenant, scope.country, active).Scan(&allowed)
			if e != nil || allowed {
				t.Fatal("cross/invalid scope", allowed, e)
			}
		}
	})
	t.Run("database-deadline-is-rechecked-after-lock-wait", func(t *testing.T) {
		subject := add()
		var deadline time.Time
		if e := root.QueryRow(ctx, `SELECT clock_timestamp()+interval '200 milliseconds'`).Scan(&deadline); e != nil {
			t.Fatal(e)
		}
		exec(`INSERT INTO identity.account_deletion_requests(id,identity_id,status,requested_at,effective_at)VALUES($1,$2,'SCHEDULED',$3,$4)`, uuid.NewString(), subject, now.Add(-time.Hour), deadline)
		writer, e := root.Begin(ctx)
		if e != nil {
			t.Fatal(e)
		}
		if _, e = writer.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "commercialgeo:"+tenant); e != nil {
			t.Fatal(e)
		}
		done := make(chan error, 1)
		go func() {
			tx, e := commercePool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
			if e != nil {
				done <- e
				return
			}
			defer tx.Rollback(ctx)
			done <- participantguard.AuthorizeNewActivity(ctx, tx, tenant, "IN", subject)
		}()
		waitForLock()
		for {
			var past bool
			if e = root.QueryRow(ctx, `SELECT clock_timestamp()>=$1`, deadline).Scan(&past); e != nil {
				t.Fatal(e)
			}
			if past {
				break
			}
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(5 * time.Millisecond):
			}
		}
		if e = writer.Commit(ctx); e != nil {
			t.Fatal(e)
		}
		select {
		case e = <-done:
			if !errors.Is(e, participantguard.ErrDenied) {
				t.Fatal("lock wait used old deletion decision", e)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	})
	t.Run("live-deletion-writer-serializes-before-authorization", func(t *testing.T) {
		subject := add()
		writer, e := root.Begin(ctx)
		if e != nil {
			t.Fatal(e)
		}
		if _, e = writer.Exec(ctx, `UPDATE identity.identities SET disabled_at=clock_timestamp()WHERE id=$1`, subject); e != nil {
			t.Fatal(e)
		}
		done := make(chan error, 1)
		go func() {
			tx, e := commercePool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
			if e != nil {
				done <- e
				return
			}
			defer tx.Rollback(ctx)
			done <- participantguard.AuthorizeNewActivity(ctx, tx, tenant, "IN", subject)
		}()
		waitForLock()
		if e = writer.Commit(ctx); e != nil {
			t.Fatal(e)
		}
		select {
		case e = <-done:
			if !errors.Is(e, participantguard.ErrDenied) {
				t.Fatal("new authorization ignored current disablement", e)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	})
	t.Run("explicit-pairing-and-208-lower-schema-compatibility", func(t *testing.T) {
		geo, _ := commercialgeo.NewService(commercePool, time.Now)
		qcom, _ := qcommerce.NewService(commercePool, time.Now)
		store, _ := checkout.NewPostgresStore(commercePool, time.Now)
		tasks, _ := fulfillment.NewPostgresService(poolFor("planext4u_fulfillment_runtime"), time.Now)
		for _, enable := range []func(context.Context) error{geo.EnableNewActivity, qcom.EnableNewActivity, store.EnableNewActivity, tasks.EnableNewActivity} {
			if e := enable(ctx); e != nil {
				t.Fatal(e)
			}
		}
		exec(`REVOKE EXECUTE ON FUNCTION identity.participant_can_start_activity(text,text,text) FROM planext4u_commerce_runtime`)
		if e := geo.Ready(ctx); e == nil {
			t.Fatal("selected feature failed open on grant outage")
		}
		exec(`GRANT EXECUTE ON FUNCTION identity.participant_can_start_activity(text,text,text) TO planext4u_commerce_runtime`)
		exec(`DROP FUNCTION identity.participant_can_start_activity(text,text,text)`)
		legacyGeo, _ := commercialgeo.NewService(commercePool, time.Now)
		legacyQ, _ := qcommerce.NewService(commercePool, time.Now)
		legacyStore, _ := checkout.NewPostgresStore(commercePool, time.Now)
		legacyTasks, _ := fulfillment.NewPostgresService(poolFor("planext4u_fulfillment_runtime"), time.Now)
		for _, ready := range []func(context.Context) error{legacyGeo.Ready, legacyQ.Ready, legacyStore.Ready, legacyTasks.Ready} {
			if e := ready(ctx); e != nil {
				t.Fatal("default legacy path now requires209", e)
			}
		}
		for _, enable := range []func(context.Context) error{legacyGeo.EnableNewActivity, legacyQ.EnableNewActivity, legacyStore.EnableNewActivity, legacyTasks.EnableNewActivity} {
			if e := enable(ctx); e == nil {
				t.Fatal("explicit new authority silently fell back on208")
			}
		}
		migrationRoot := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
		if migrationRoot == "" {
			migrationRoot = "../../migrations"
		}
		raw, e := os.ReadFile(filepath.Join(migrationRoot, "identity/000016_new_activity_subject_authority.up.sql"))
		if e != nil {
			t.Fatal(e)
		}
		exec(string(raw))
	})
}
