//go:build integration

package adreconciliation

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/adcashevidence"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
)

type evidenceFixture struct {
	remittance func(adcashevidence.Lookup) (adcashevidence.Remittance, error)
	movement   func(context.Context, adcashevidence.Lookup) (adcashevidence.BankMovement, error)
}

func (f evidenceFixture) ReadRemittance(_ context.Context, lookup adcashevidence.Lookup) (adcashevidence.Remittance, error) {
	return f.remittance(lookup)
}

func (f evidenceFixture) ReadBankMovement(ctx context.Context, lookup adcashevidence.Lookup) (adcashevidence.BankMovement, error) {
	return f.movement(ctx, lookup)
}

func newEvidence(remittanceReference string) evidenceFixture {
	now := time.Now().UTC().Truncate(time.Microsecond)
	return evidenceFixture{
		remittance: func(l adcashevidence.Lookup) (adcashevidence.Remittance, error) {
			return adcashevidence.Remittance{
				Scope: l.Scope, AuthorityID: "publisher-source", Reference: l.Reference, Currency: "INR",
				AmountMinor: 93101, FinalizedAt: now.Add(-3 * time.Hour), ObservedAt: now, EvidenceSHA256: strings.Repeat("a", 64),
			}, nil
		},
		movement: func(_ context.Context, l adcashevidence.Lookup) (adcashevidence.BankMovement, error) {
			return adcashevidence.BankMovement{
				Scope: l.Scope, AuthorityID: "bank-source", Reference: l.Reference, RemittanceAuthorityID: "publisher-source",
				RemittanceReference: remittanceReference, Currency: "INR", AmountMinor: 93101,
				SettledAt: now.Add(-2 * time.Hour), ObservedAt: now, EvidenceSHA256: strings.Repeat("b", 64),
			}, nil
		},
	}
}

func TestPostgresAdvertisingCashReconciliation(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "ADVERTISING_CASH_DATABASE_TEST_URL")
	pool := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_runtime")
	owner := integrationfixture.RuntimePool(t, ctx, root, "planext4u_configuration_owner")
	commerce := integrationfixture.RuntimePool(t, ctx, root, "planext4u_commerce_runtime")
	request := ApplyRequest{
		ChangeID: "change-" + strings.Repeat("c", 64), TenantID: uuid.NewString(), CountryCode: "IN",
		Provider: "ADMOB", PublisherID: "publisher-1", SettlementAccountID: "account-1",
		RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Reconcile reviewed publisher cash credit",
		RemittanceReference: "remittance-1", BankMovementReference: "deposit-1",
	}
	guard := func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended('test-advertising-cash-authority',0))`)
		return err
	}
	denied := func(context.Context, pgx.Tx) error { return ErrForbidden }
	noop := func(context.Context, pgx.Tx) error { return nil }
	var evidenceCalls atomic.Int64
	verified := newEvidence(request.RemittanceReference)
	reader := evidenceFixture{
		remittance: func(l adcashevidence.Lookup) (adcashevidence.Remittance, error) {
			evidenceCalls.Add(1)
			if pool.Stat().AcquiredConns() != 0 {
				t.Error("remittance read retained the owner connection")
			}
			return verified.remittance(l)
		},
		movement: func(ctx context.Context, l adcashevidence.Lookup) (adcashevidence.BankMovement, error) {
			evidenceCalls.Add(1)
			if pool.Stat().AcquiredConns() != 0 {
				t.Error("bank read retained the owner connection")
			}
			return verified.movement(ctx, l)
		},
	}
	svc := NewService(pool, reader)
	if err := svc.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	for _, wrongRole := range []*Service{NewService(owner, reader), NewService(commerce, reader)} {
		if err := wrongRole.Ready(ctx); !errors.Is(err, ErrForbidden) {
			t.Fatalf("unexpected readiness for other role: %v", err)
		}
	}
	if _, err := svc.Apply(ctx, request, denied, noop); !errors.Is(err, ErrForbidden) || evidenceCalls.Load() != 0 {
		t.Fatalf("unauthorized evidence access: %v, calls %d", err, evidenceCalls.Load())
	}

	for _, test := range []struct {
		name   string
		change func(*adcashevidence.BankMovement)
	}{
		{"tenant", func(b *adcashevidence.BankMovement) { b.Scope.TenantID = uuid.NewString() }},
		{"country", func(b *adcashevidence.BankMovement) { b.Scope.CountryCode = "NG" }},
		{"provider", func(b *adcashevidence.BankMovement) { b.Scope.Provider = "OTHER" }},
		{"publisher", func(b *adcashevidence.BankMovement) { b.Scope.PublisherID = "publisher-2" }},
		{"account", func(b *adcashevidence.BankMovement) { b.Scope.SettlementAccountID = "account-2" }},
		{"reference", func(b *adcashevidence.BankMovement) { b.Reference = "deposit-2" }},
		{"authority", func(b *adcashevidence.BankMovement) { b.AuthorityID = b.RemittanceAuthorityID }},
		{"linked authority", func(b *adcashevidence.BankMovement) { b.RemittanceAuthorityID = "other-publisher-source" }},
		{"linked reference", func(b *adcashevidence.BankMovement) { b.RemittanceReference = "remittance-2" }},
		{"currency", func(b *adcashevidence.BankMovement) { b.Currency = "NGN" }},
		{"amount", func(b *adcashevidence.BankMovement) { b.AmountMinor-- }},
		{"zero", func(b *adcashevidence.BankMovement) { b.AmountMinor = 0 }},
		{"debit", func(b *adcashevidence.BankMovement) { b.AmountMinor *= -1 }},
		{"digest", func(b *adcashevidence.BankMovement) { b.EvidenceSHA256 = "unverified" }},
		{"settlement time", func(b *adcashevidence.BankMovement) { b.SettledAt = b.ObservedAt.Add(time.Hour) }},
	} {
		t.Run("mismatch/"+test.name, func(t *testing.T) {
			bad := evidenceFixture{remittance: verified.remittance, movement: func(ctx context.Context, l adcashevidence.Lookup) (adcashevidence.BankMovement, error) {
				b, err := verified.movement(ctx, l)
				test.change(&b)
				return b, err
			}}
			if _, err := NewService(pool, bad).Apply(ctx, request, guard, func(context.Context, pgx.Tx) error {
				t.Error("unmatched cash reached approval finalization")
				return nil
			}); !errors.Is(err, ErrEvidence) {
				t.Fatalf("unmatched evidence accepted: %v", err)
			}
		})
	}
	broken := evidenceFixture{remittance: func(adcashevidence.Lookup) (adcashevidence.Remittance, error) {
		return adcashevidence.Remittance{}, adcashevidence.ErrUnavailable
	}}
	if _, err := NewService(pool, broken).Apply(ctx, request, guard, noop); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("authority outage: %v", err)
	}

	if _, err := root.Exec(ctx, `INSERT INTO admin.changes
		(id, revision, tenant_id, country, command, risk, status, requested_by, created_at, updated_at)
		VALUES($1,1,$2,$3,'{}','HIGH','PENDING_APPROVAL',$4,clock_timestamp(),clock_timestamp())`,
		request.ChangeID, request.TenantID, request.CountryCode, request.RequestedBy); err != nil {
		t.Fatal(err)
	}
	writeApproval := func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE admin.changes SET status='EXECUTED', revision=revision+1, approved_by=$2
			WHERE id=$1 AND status='PENDING_APPROVAL'`, request.ChangeID, request.ApprovedBy)
		if err == nil && tag.RowsAffected() != 1 {
			return ErrConflict
		}
		return err
	}
	checkCommit := func(status string, count int) {
		t.Helper()
		var gotStatus string
		var gotCount int
		if err := root.QueryRow(ctx, `SELECT c.status,
			(SELECT count(*) FROM configuration.advertising_cash_receipts r WHERE r.change_id=c.id)
			FROM admin.changes c WHERE c.id=$1`, request.ChangeID).Scan(&gotStatus, &gotCount); err != nil || gotStatus != status || gotCount != count {
			t.Fatalf("approval and receipt: %s/%d, want %s/%d: %v", gotStatus, gotCount, status, count, err)
		}
	}
	checkCommit("PENDING_APPROVAL", 0)
	active := true
	changedDuringEvidence := verified
	changedDuringEvidence.movement = func(ctx context.Context, l adcashevidence.Lookup) (adcashevidence.BankMovement, error) {
		var lockFree bool
		if err := root.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended('test-advertising-cash-authority',0))`).Scan(&lockFree); err != nil || !lockFree {
			t.Errorf("evidence I/O held an authority lock: %t, %v", !lockFree, err)
		}
		active = false
		return verified.movement(ctx, l)
	}
	if _, err := NewService(pool, changedDuringEvidence).Apply(ctx, request, func(ctx context.Context, tx pgx.Tx) error {
		if !active {
			return ErrForbidden
		}
		return guard(ctx, tx)
	}, writeApproval); !errors.Is(err, ErrForbidden) {
		t.Fatalf("authority was not checked after evidence I/O: %v", err)
	}
	checkCommit("PENDING_APPROVAL", 0)

	failed := errors.New("synthetic approval audit failure")
	if _, err := svc.Apply(ctx, request, guard, func(ctx context.Context, tx pgx.Tx) error {
		if err := writeApproval(ctx, tx); err != nil {
			return err
		}
		return failed
	}); !errors.Is(err, failed) {
		t.Fatalf("approval failure: %v", err)
	}
	checkCommit("PENDING_APPROVAL", 0)
	checks := 0
	if _, err := svc.Apply(ctx, request, func(ctx context.Context, tx pgx.Tx) error {
		checks++
		if checks == 3 {
			return ErrForbidden
		}
		return guard(ctx, tx)
	}, writeApproval); !errors.Is(err, ErrForbidden) || checks != 3 {
		t.Fatalf("approval-time authority expiry was ignored: %v, %d checks", err, checks)
	}
	checkCommit("PENDING_APPROVAL", 0)
	got, err := svc.Apply(ctx, request, guard, writeApproval)
	if err != nil || got.ChangeID != request.ChangeID || got.AmountMinor != 93101 || got.Currency != "INR" || got.RecordedAt.IsZero() ||
		got.RemittanceEvidenceSHA256 != strings.Repeat("a", 64) || got.BankEvidenceSHA256 != strings.Repeat("b", 64) ||
		got.RemittanceFinalizedAt.IsZero() || got.BankSettledAt.IsZero() || got.ApprovedBy != request.ApprovedBy {
		t.Fatalf("committed receipt mismatch: %+v, %v", got, err)
	}
	checkCommit("EXECUTED", 1)
	if replay, err := NewService(pool, broken).Apply(ctx, request, guard, writeApproval); err != nil || replay != got {
		t.Fatalf("lost acknowledgement replay with outage: %+v, %v", replay, err)
	}
	if _, err := svc.Apply(ctx, request, denied, noop); !errors.Is(err, ErrForbidden) {
		t.Fatalf("revoked authority exposed an old receipt: %v", err)
	}
	changed := request
	changed.Reason = "Different reason for the same approval"
	if _, err := NewService(pool, broken).Apply(ctx, changed, guard, noop); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed replay accepted: %v", err)
	}

	for _, pair := range []struct{ remittance, movement string }{{"remittance-1", "deposit-2"}, {"remittance-2", "deposit-1"}} {
		changed = request
		changed.ChangeID, changed.TenantID, changed.CountryCode = uuid.NewString(), uuid.NewString(), "NG"
		changed.RemittanceReference, changed.BankMovementReference = pair.remittance, pair.movement
		if _, err := NewService(pool, newEvidence(pair.remittance)).Apply(ctx, changed, guard, noop); !errors.Is(err, ErrConflict) {
			t.Fatalf("physical source reused across approval or scope: %v", err)
		}
	}

	for _, sameChange := range []bool{true, false} {
		a, b := request, request
		a.ChangeID, a.RemittanceReference, a.BankMovementReference = uuid.NewString(), uuid.NewString(), uuid.NewString()
		b = a
		if !sameChange {
			b.ChangeID = uuid.NewString()
		}
		concurrent := newEvidence(a.RemittanceReference)
		readMovement := concurrent.movement
		ready, release := make(chan struct{}, 2), make(chan struct{})
		concurrent.movement = func(ctx context.Context, lookup adcashevidence.Lookup) (adcashevidence.BankMovement, error) {
			ready <- struct{}{}
			select {
			case <-ctx.Done():
				return adcashevidence.BankMovement{}, ctx.Err()
			case <-release:
				return readMovement(ctx, lookup)
			}
		}
		racing := NewService(pool, concurrent)
		var finalized atomic.Int64
		type result struct {
			r   Receipt
			err error
		}
		results := make(chan result, 2)
		for _, input := range []ApplyRequest{a, b} {
			go func() {
				r, err := racing.Apply(ctx, input, guard, func(context.Context, pgx.Tx) error {
					finalized.Add(1)
					return nil
				})
				results <- result{r, err}
			}()
		}
		for range 2 {
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case early := <-results:
				close(release)
				t.Fatalf("approval bypassed concurrent evidence read: %+v", early)
			case <-ready:
			}
		}
		close(release)
		first, second := <-results, <-results
		if finalized.Load() != 1 || (sameChange && (first.err != nil || second.err != nil || first.r != second.r)) ||
			(!sameChange && !((first.err == nil && errors.Is(second.err, ErrConflict)) || (second.err == nil && errors.Is(first.err, ErrConflict)))) {
			t.Fatalf("concurrency same change %t: %v, %v, finalized %d", sameChange, first.err, second.err, finalized.Load())
		}
	}

	page, err := svc.List(ctx, request.TenantID, request.CountryCode, "", 1, guard)
	if err != nil || len(page) != 1 || page[0].ChangeID == request.ChangeID {
		t.Fatalf("newest scoped receipt: %+v, %v", page, err)
	}
	older, err := svc.List(ctx, request.TenantID, request.CountryCode, page[0].ChangeID, 0, guard)
	if err != nil || len(older) != 2 || older[1] != got {
		t.Fatalf("scoped cursor skipped or duplicated receipts: %+v, %v", older, err)
	}
	for _, crossScope := range []struct{ tenant, country string }{{request.TenantID, "NG"}, {uuid.NewString(), request.CountryCode}} {
		if receipts, err := svc.List(ctx, crossScope.tenant, crossScope.country, "", 0, guard); err != nil || len(receipts) != 0 {
			t.Fatalf("cross-scope receipts exposed: %+v, %v", receipts, err)
		}
		if _, err := svc.List(ctx, crossScope.tenant, crossScope.country, request.ChangeID, 0, guard); !errors.Is(err, ErrInvalid) {
			t.Fatalf("cross-scope cursor was accepted: %v", err)
		}
	}
	if _, err := svc.List(ctx, request.TenantID, request.CountryCode, "", 0, denied); !errors.Is(err, ErrForbidden) {
		t.Fatalf("unscoped read was accepted: %v", err)
	}
	for _, sql := range []string{
		`UPDATE configuration.advertising_cash_receipts SET amount_minor=1`,
		`DELETE FROM configuration.advertising_cash_receipts`,
		`TRUNCATE configuration.advertising_cash_receipts`,
	} {
		if _, err := pool.Exec(ctx, sql); err == nil {
			t.Fatalf("runtime mutated immutable ledger: %s", sql)
		}
		if _, err := owner.Exec(ctx, sql); err == nil {
			t.Fatalf("owner trigger allowed ledger mutation: %s", sql)
		}
	}
	migrationRoot := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if migrationRoot == "" {
		migrationRoot = "../../migrations"
	}
	files, err := migrations.Discover(migrationRoot)
	if err != nil {
		t.Fatal(err)
	}
	// Target the cash ledger migration even when newer configuration
	// migrations are present in the test cohort.
	cashMigration := slices.IndexFunc(files, func(m migrations.Migration) bool {
		return m.Service == "configuration" && m.Version == 18 && m.Name == "advertising_cash_receipts"
	})
	if cashMigration < 0 {
		t.Fatal("advertising cash ledger migration is missing")
	}
	connection, err := root.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	runner, err := migrations.NewRunner(connection.Conn())
	if err != nil {
		connection.Release()
		t.Fatal(err)
	}
	err = runner.Down(ctx, files[cashMigration:cashMigration+1], "configuration", 1)
	connection.Release()
	if err == nil || !strings.Contains(err.Error(), "cannot drop a ledger with reconciled advertising cash receipts") {
		t.Fatalf("rollback did not preserve the immutable receipts: %v", err)
	}
	checkCommit("EXECUTED", 1)
}
