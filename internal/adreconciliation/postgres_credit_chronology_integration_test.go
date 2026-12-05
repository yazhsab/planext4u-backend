//go:build integration

package adreconciliation

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/yazhsab/planext4u-backend/internal/adcashevidence"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
)

func TestPostgresAdvertisingCashCreditChronology(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "ADVERTISING_CASH_DATABASE_TEST_URL")
	pool := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_runtime")
	migrationRoot := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if migrationRoot == "" {
		migrationRoot = "../../migrations"
	}
	all, err := migrations.Discover(migrationRoot)
	if err != nil {
		t.Fatal(err)
	}
	var chronology []migrations.Migration
	for _, item := range all {
		if item.Service == "configuration" && item.Version == 22 && item.Name == "advertising_cash_credit_chronology" {
			chronology = append(chronology, item)
		}
	}
	if len(chronology) != 1 {
		t.Fatal("advertising cash credit chronology migration missing")
	}
	conn, err := root.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	runner, err := migrations.NewRunner(conn.Conn())
	if err != nil {
		t.Fatal(err)
	}
	if err := runner.Down(ctx, chronology, "configuration", 1); err != nil {
		t.Fatal(err)
	}
	clock := func() time.Time {
		t.Helper()
		var now time.Time
		if err := root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
			t.Fatal(err)
		}
		return now
	}
	now := clock()
	legacy := rawCashEntry{
		change: "change-" + strings.Repeat("c", 64), tenant: uuid.NewString(), country: "IN", provider: "ADMOB",
		publisher: "publisher-alias", account: "settlement-alias", currency: "INR", amount: 93101,
		requester: uuid.NewString(), approver: uuid.NewString(), publisherAuthority: "publisher-source", publisherRef: "legacy-payment",
		bankAuthority: "bank-source", bankRef: "legacy-credit", publisherTime: now.Add(-time.Hour), bankTime: now.Add(time.Hour),
	}
	if err := legacy.insert(ctx, pool, false); err != nil {
		t.Fatal("legacy receipt fixture", err)
	}
	legacyRow := func() []byte {
		t.Helper()
		var raw []byte
		if err := pool.QueryRow(ctx, `SELECT to_jsonb(r) FROM configuration.advertising_cash_receipts r WHERE change_id=$1`, legacy.change).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		return raw
	}
	before := legacyRow()
	verified := newEvidence("fresh-payment")
	service := NewService(pool, verified)
	if err := service.Ready(ctx); !errors.Is(err, ErrForbidden) {
		t.Fatalf("writes were ready without owner chronology: %v", err)
	}
	if err := NewService(pool, nil).ReadyRead(ctx); err != nil {
		t.Fatalf("history unavailable before chronology migration: %v", err)
	}
	if err := runner.Up(ctx, chronology, "configuration"); err != nil {
		t.Fatal(err)
	}
	if err := service.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(legacyRow(), before) {
		t.Fatal("chronology migration changed immutable legacy receipt bytes")
	}

	// Restricted SQL callers cannot make future evidence effective by
	// supplying their own recording time. The two authority clocks are independent.
	insert := func(change, suffix string, publisherAt, bankAt, claimedAt time.Time) (time.Time, error) {
		var recorded time.Time
		err := pool.QueryRow(ctx, `INSERT INTO configuration.advertising_cash_receipts
			(change_id,tenant_id,country_code,provider,publisher_id,settlement_account_id,requested_by,approved_by,request_sha256,
			 remittance_authority_id,remittance_reference,remittance_evidence_sha256,remittance_finalized_at,
			 bank_authority_id,bank_movement_reference,bank_evidence_sha256,bank_settled_at,currency,amount_minor,recorded_at)
			SELECT $1,tenant_id,country_code,provider,publisher_id,settlement_account_id,requested_by,approved_by,request_sha256,
			 remittance_authority_id,remittance_reference||$2,remittance_evidence_sha256,$3,
			 bank_authority_id,bank_movement_reference||$2,bank_evidence_sha256,$4,currency,amount_minor,$5
			FROM configuration.advertising_cash_receipts WHERE change_id=$6 RETURNING recorded_at`,
			change, suffix, publisherAt, bankAt, claimedAt, legacy.change).Scan(&recorded)
		return recorded, err
	}
	for _, timePair := range [][2]time.Time{{now.Add(time.Hour), now}, {now, now.Add(time.Hour)}} {
		_, err := insert(uuid.NewString(), "-future", timePair[0], timePair[1], now.Add(24*time.Hour))
		var violation *pgconn.PgError
		if !errors.As(err, &violation) || violation.Code != "23514" || violation.ConstraintName != "advertising_cash_credit_effective_time" {
			t.Fatalf("restricted SQL accepted future evidence with forged recording time: %v", err)
		}
	}
	started := clock()
	recorded, err := insert(uuid.NewString(), "-effective", now.Add(-time.Hour), now.Add(-2*time.Hour), now.AddDate(-1, 0, 0))
	if err != nil || recorded.Before(started) || recorded.After(clock()) {
		t.Fatalf("recording time did not come from the database clock: %v, %v", recorded, err)
	}

	request := ApplyRequest{ChangeID: "change-" + strings.Repeat("d", 64), TenantID: legacy.tenant, CountryCode: legacy.country,
		Provider: legacy.provider, PublisherID: legacy.publisher, SettlementAccountID: legacy.account,
		RequestedBy: legacy.requester, ApprovedBy: legacy.approver, Reason: "Reconcile only independently settled cash",
		RemittanceReference: "fresh-payment", BankMovementReference: "fresh-credit"}
	if _, err := root.Exec(ctx, `INSERT INTO admin.changes
		(id,revision,tenant_id,country,command,risk,status,requested_by,created_at,updated_at)
		VALUES($1,1,$2,$3,'{}','HIGH','PENDING_APPROVAL',$4,clock_timestamp(),clock_timestamp())`,
		request.ChangeID, request.TenantID, request.CountryCode, request.RequestedBy); err != nil {
		t.Fatal(err)
	}
	guard := func(context.Context, pgx.Tx) error { return nil }
	finalize := func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE admin.changes SET status='EXECUTED',revision=revision+1,approved_by=$2 WHERE id=$1`,
			request.ChangeID, request.ApprovedBy)
		return err
	}
	future := verified
	future.movement = func(ctx context.Context, lookup adcashevidence.Lookup) (adcashevidence.BankMovement, error) {
		movement, err := verified.movement(ctx, lookup)
		movement.SettledAt, movement.ObservedAt = now.Add(time.Hour), now.Add(time.Hour)
		return movement, err
	}
	if _, err := NewService(pool, future).Apply(ctx, request, guard, finalize); !errors.Is(err, ErrEvidence) {
		t.Fatalf("owner credited evidence effective after recording: %v", err)
	}
	var untouched bool
	if err := root.QueryRow(ctx, `SELECT status='PENDING_APPROVAL' AND revision=1
		AND NOT EXISTS(SELECT FROM configuration.advertising_cash_change_claims WHERE change_id=$1)
		AND NOT EXISTS(SELECT FROM configuration.advertising_cash_source_claims WHERE reference IN ('fresh-payment','fresh-credit'))
		FROM admin.changes WHERE id=$1`, request.ChangeID).Scan(&untouched); err != nil || !untouched {
		t.Fatalf("future evidence consumed approvals or source claims: %t, %v", untouched, err)
	}
	receipt, err := service.Apply(ctx, request, guard, finalize)
	if err != nil || receipt.ChangeID != request.ChangeID || receipt.RecordedAt.Before(receipt.BankSettledAt) {
		t.Fatalf("effective evidence could not retry the exact proposal: %+v, %v", receipt, err)
	}
	replay, err := NewService(pool, future).Apply(ctx, request, guard, finalize)
	if err != nil || replay != receipt {
		t.Fatalf("exact committed replay changed the original receipt: %+v, %v", replay, err)
	}
	if err := runner.Down(ctx, chronology, "configuration", 1); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(legacyRow(), before) {
		t.Fatal("chronology rollback changed immutable legacy receipt bytes")
	}
	if replay, err := NewService(pool, future).Apply(ctx, request, guard, finalize); err != nil || replay != receipt {
		t.Fatalf("chronology rollback changed the exact committed receipt: %+v, %v", replay, err)
	}
}
