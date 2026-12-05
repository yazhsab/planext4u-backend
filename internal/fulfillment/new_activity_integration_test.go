//go:build integration

package fulfillment

import (
	"context"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"os"
	"testing"
	"time"
)

func TestPostgresNewActivityOfferAdmissionRechecksAfterTaskLockAndPreservesAcceptedReplay(t *testing.T) {
	dsn := os.Getenv("FULFILLMENT_NEW_ACTIVITY_DATABASE_TEST_URL")
	if dsn == "" {
		t.Skip("FULFILLMENT_NEW_ACTIVITY_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	root, e := pgxpool.New(ctx, dsn)
	if e != nil {
		t.Fatal(e)
	}
	defer root.Close()
	migrationRoot := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if migrationRoot == "" {
		migrationRoot = "../../migrations"
	}
	all, e := migrations.Discover(migrationRoot)
	if e != nil {
		t.Fatal(e)
	}
	connection, e := root.Acquire(ctx)
	if e != nil {
		t.Fatal(e)
	}
	runner, _ := migrations.NewRunner(connection.Conn())
	e = runner.Up(ctx, all, "all")
	connection.Release()
	if e != nil {
		t.Fatal(e)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	seedPostgresFulfillment(t, ctx, root, now)
	cfg := root.Config().Copy()
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, e := c.Exec(ctx, `SET ROLE planext4u_fulfillment_runtime`)
		return e
	}
	cfg.MaxConns = 1
	cfg.ConnConfig.RuntimeParams["application_name"] = "new-activity-offer-" + uuid.NewString()
	owner, e := pgxpool.NewWithConfig(ctx, cfg)
	if e != nil {
		t.Fatal(e)
	}
	defer owner.Close()
	s, _ := NewPostgresService(owner, func() time.Time { return now })
	s.SetDispatchAuthority(domainTestDispatchAuthority{})
	if e = s.EnableNewActivity(ctx); e != nil {
		t.Fatal(e)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, e := root.Exec(ctx, q, args...); e != nil {
			t.Fatal(e)
		}
	}
	addRider := func() Actor {
		t.Helper()
		a := Actor{TenantID: fulfillmentTenantOne, Country: "IN", Subject: uuid.NewString(), Roles: []string{"RIDER"}}
		exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at)VALUES($1,$2,'fixture',$1,$3)`, a.Subject, a.TenantID, now)
		exec(`INSERT INTO identity.identity_roles(identity_id,role,granted_at)VALUES($1,'RIDER',$2)`, a.Subject, now)
		exec(`INSERT INTO fulfillment.rider_profiles(id,tenant_id,country,rider_identity_id,revision,status,full_name,phone_masked,vehicle_type,vehicle_number,bank_reference,bank_status,zones,max_concurrent,documents,created_at,updated_at)VALUES($1,$2,'IN',$3,1,'APPROVED','Synthetic authority fixture','***1234','BIKE','SYNTHETIC','synthetic-bank-reference','VERIFIED',ARRAY['600001'],2,'[]',$4,$4)`, uuid.NewString(), a.TenantID, a.Subject, now)
		if _, _, e := s.StartDuty(a, "new-activity-duty-"+a.Subject, "600001"); e != nil {
			t.Fatal(e)
		}
		return a
	}
	dispatch := Actor{TenantID: fulfillmentTenantOne, Country: "IN", Subject: fulfillmentDispatch, Roles: []string{"DISPATCH"}, MFAVerified: true}
	offer := func() DeliveryTask {
		t.Helper()
		seed := postgresFulfillmentTaskSeed(uuid.NewString(), uuid.NewString())
		task, e := s.SeedTask(dispatch, seed)
		if e != nil {
			t.Fatal(e)
		}
		task, _, e = s.OfferTask(dispatch, "new-activity-offer-"+task.ID, task.ID, task.Revision)
		if e != nil {
			t.Fatal(e)
		}
		return task
	}
	rider := addRider()
	task := offer()
	key := "new-activity-accept-original"
	accepted, _, e := s.AcceptOffer(rider, key, task.ID, task.Revision)
	if e != nil || accepted.Status != "ASSIGNED" {
		t.Fatal(accepted, e)
	}
	exec(`INSERT INTO identity.account_deletion_requests(id,identity_id,status,requested_at,effective_at)VALUES($1,$2,'SCHEDULED',clock_timestamp()-interval '1 hour',clock_timestamp()-interval '1 second')`, uuid.NewString(), rider.Subject)
	replay, replayed, e := s.AcceptOffer(rider, key, task.ID, task.Revision)
	if e != nil || !replayed || replay.ID != accepted.ID || replay.AssignedRiderID != rider.Subject {
		t.Fatal("original accepted authority changed", replayed, e)
	}
	next := offer()
	if _, _, e = s.AcceptOffer(rider, "new-activity-reject-new", next.ID, next.Revision); !errors.Is(e, ErrForbidden) {
		t.Fatal("deleted rider accepted new work", e)
	}
	waitingRider := addRider()
	waiting := offer()
	var deadline time.Time
	if e = root.QueryRow(ctx, `SELECT clock_timestamp()+interval '1 second'`).Scan(&deadline); e != nil {
		t.Fatal(e)
	}
	exec(`INSERT INTO identity.account_deletion_requests(id,identity_id,status,requested_at,effective_at)VALUES($1,$2,'SCHEDULED',$3,$4)`, uuid.NewString(), waitingRider.Subject, now.Add(-time.Hour), deadline)
	hold, e := root.Begin(ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer hold.Rollback(ctx)
	if _, e = hold.Exec(ctx, `SELECT id FROM fulfillment.delivery_tasks WHERE id=$1 FOR UPDATE`, waiting.ID); e != nil {
		t.Fatal(e)
	}
	done := make(chan error, 1)
	go func() {
		_, _, e := s.AcceptOffer(waitingRider, "new-activity-held-task", waiting.ID, waiting.Revision)
		done <- e
	}()
	until := time.Now().Add(5 * time.Second)
	for {
		var blocked bool
		if e = root.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database()AND application_name=$1 AND wait_event_type='Lock' AND query LIKE '%FROM fulfillment.delivery_tasks%')`, cfg.ConnConfig.RuntimeParams["application_name"]).Scan(&blocked); e != nil {
			t.Fatal(e)
		}
		if blocked {
			break
		}
		if time.Now().After(until) {
			t.Fatal("no real task-row waiter")
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}
	for {
		var due bool
		if e = root.QueryRow(ctx, `SELECT clock_timestamp()>=$1`, deadline).Scan(&due); e != nil {
			t.Fatal(e)
		}
		if due {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}
	if e = hold.Commit(ctx); e != nil {
		t.Fatal(e)
	}
	select {
	case e = <-done:
		if !errors.Is(e, ErrForbidden) {
			t.Fatal("first activity crossed actual deletion deadline while row-locked", e)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	var status string
	var assigned *string
	var revision int64
	if e = root.QueryRow(ctx, `SELECT status,assigned_rider_identity_id::text,revision FROM fulfillment.delivery_tasks WHERE id=$1`, waiting.ID).Scan(&status, &assigned, &revision); e != nil || status != "OFFERED" || assigned != nil || revision != waiting.Revision {
		t.Fatal("denied assignment mutated original task", status, assigned, revision, e)
	}
	// No accepted earning/payment/payout authority is redefined by identity16.
	var historical bool
	if e = root.QueryRow(ctx, `SELECT identity.participant_is_operational($1,'IN',$2)`, rider.TenantID, rider.Subject).Scan(&historical); e != nil || !historical {
		t.Fatal("due deletion invalidated historical operational proof", historical, e)
	}
}
