//go:build integration

package adreconciliation

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/adcashevidence"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
)

type splitCreditEvidenceFixture struct {
	evidenceFixture
	publisher func(context.Context, adcashevidence.Lookup) (adcashevidence.SplitRemittance, error)
	account   func(context.Context, adcashevidence.Lookup) (adcashevidence.SplitCreditConfirmation, error)
}

func (f splitCreditEvidenceFixture) ReadSplitRemittance(c context.Context, l adcashevidence.Lookup) (adcashevidence.SplitRemittance, error) {
	return f.publisher(c, l)
}
func (f splitCreditEvidenceFixture) ReadSplitCreditConfirmation(c context.Context, l adcashevidence.Lookup) (adcashevidence.SplitCreditConfirmation, error) {
	return f.account(c, l)
}

func TestPostgresAdvertisingSplitCreditsConserveCashAndOriginalEarnings(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "ADVERTISING_SPLIT_CREDITS_DATABASE_TEST_URL")
	basePool := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_runtime")
	cfg := basePool.Config()
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	owner := integrationfixture.RuntimePool(t, ctx, root, "planext4u_configuration_owner")
	now := time.Now().UTC().Truncate(time.Microsecond)
	base := SplitCreditRequest{TenantID: uuid.NewString(), CountryCode: "IN", Provider: "ADMOB", PublisherID: "split-publisher", SettlementAccountID: "split-account",
		RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Reconcile independently verified complete split credits"}
	newRequest := func(reference string) SplitCreditRequest {
		r := base
		r.ChangeID = "change-" + strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "")
		r.PublisherRemittanceReference = reference
		r.AccountConfirmationReference = "confirmation:" + reference
		return r
	}
	plain := func(r SplitCreditRequest) ApplyRequest {
		return ApplyRequest{ChangeID: r.ChangeID, TenantID: r.TenantID, CountryCode: r.CountryCode, Provider: r.Provider, PublisherID: r.PublisherID, SettlementAccountID: r.SettlementAccountID,
			RequestedBy: r.RequestedBy, ApprovedBy: r.ApprovedBy, Reason: r.Reason, RemittanceReference: r.PublisherRemittanceReference, BankMovementReference: r.AccountConfirmationReference}
	}
	guard := func(context.Context, pgx.Tx) error { return nil }
	denied := func(context.Context, pgx.Tx) error { return ErrForbidden }
	seedIDs := []string{}
	for _, seed := range []struct {
		ref    string
		amount int64
	}{{"original-a", 100000}, {"original-b", 50000}} {
		r := newRequest(seed.ref)
		e := newEvidence(seed.ref)
		readP, readB := e.remittance, e.movement
		e.remittance = func(l adcashevidence.Lookup) (adcashevidence.Remittance, error) {
			v, err := readP(l)
			v.AmountMinor = seed.amount
			v.FinalizedAt = now.Add(-12 * time.Hour)
			return v, err
		}
		e.movement = func(c context.Context, l adcashevidence.Lookup) (adcashevidence.BankMovement, error) {
			v, err := readB(c, l)
			v.AmountMinor = seed.amount
			v.SettledAt = now.Add(-11 * time.Hour)
			return v, err
		}
		if _, err := NewService(pool, e).Apply(ctx, plain(r), guard, guard); err != nil {
			t.Fatal(err)
		}
		seedIDs = append(seedIDs, r.ChangeID)
	}
	var protectedCash string
	if err := root.QueryRow(ctx, `SELECT jsonb_agg(to_jsonb(r) ORDER BY change_id)::text FROM configuration.advertising_cash_receipts r WHERE change_id=ANY($1)`, seedIDs).Scan(&protectedCash); err != nil {
		t.Fatal(err)
	}
	path := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if path == "" {
		path = "../../migrations"
	}
	all, err := migrations.Discover(path)
	if err != nil {
		t.Fatal(err)
	}
	var migration migrations.Migration
	var later []migrations.Migration
	for _, m := range all {
		if m.Service == "configuration" && m.Version == 31 {
			migration = m
		}
		if m.Service == "configuration" && m.Version > 31 {
			later = append(later, m)
		}
	}
	if migration.Up == "" {
		t.Fatal("split-credit migration is missing")
	}
	t.Run("unused downgrade preserves historic cash and owner readiness", func(t *testing.T) {
		tx, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		for i := len(later) - 1; i >= 0; i-- {
			if _, err := tx.Exec(ctx, later[i].Down); err != nil {
				t.Fatal(err)
			}
		}
		if _, err = tx.Exec(ctx, migration.Down); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(ctx, migration.Up); err != nil {
			t.Fatal(err)
		}
		for _, m := range later {
			if _, err := tx.Exec(ctx, m.Up); err != nil {
				t.Fatal(err)
			}
		}
		if _, err = tx.Exec(ctx, `SET LOCAL ROLE planext4u_admin_runtime`); err != nil {
			t.Fatal(err)
		}
		if err = splitCreditReady(ctx, tx); err != nil {
			t.Fatal(err)
		}
	})
	var calls atomic.Int64
	var concurrent atomic.Bool
	build := func(r SplitCreditRequest, cash, gross int64, at time.Time, deductions []adcashevidence.NettingDeduction) splitCreditEvidenceFixture {
		scope := r.scope()
		p := adcashevidence.SplitRemittance{SplitRemittanceClaims: adcashevidence.SplitRemittanceClaims{Scope: scope, AuthorityID: "publisher-source", Reference: r.PublisherRemittanceReference, Currency: "INR", AmountMinor: cash, GrossAmountMinor: gross,
			Transfers: []adcashevidence.SplitTransfer{{Reference: r.PublisherRemittanceReference + ":transfer:1", AmountMinor: cash / 2, IssuedAt: at.Add(-time.Hour)},
				{Reference: r.PublisherRemittanceReference + ":transfer:2", AmountMinor: cash - cash/2, IssuedAt: at}}, Deductions: deductions, FinalizedAt: at}, ObservedAt: now}
		p.EvidenceSHA256, _ = adcashevidence.SplitRemittanceFingerprint(p.SplitRemittanceClaims)
		a := adcashevidence.SplitCreditConfirmation{SplitCreditConfirmationClaims: adcashevidence.SplitCreditConfirmationClaims{Scope: scope, AuthorityID: "bank-source", Reference: r.AccountConfirmationReference,
			PublisherAuthorityID: p.AuthorityID, PublisherRemittanceReference: p.Reference, PublisherEvidenceSHA256: p.EvidenceSHA256, Currency: "INR", AmountMinor: cash,
			Credits: []adcashevidence.SplitCredit{{TransferReference: p.Transfers[0].Reference, BankMovementReference: r.PublisherRemittanceReference + ":bank:1", AmountMinor: p.Transfers[0].AmountMinor, SettledAt: at.Add(15 * time.Minute)},
				{TransferReference: p.Transfers[1].Reference, BankMovementReference: r.PublisherRemittanceReference + ":bank:2", AmountMinor: p.Transfers[1].AmountMinor, SettledAt: at.Add(30 * time.Minute)}}, FinalizedAt: at.Add(time.Hour)}, ObservedAt: now}
		a.EvidenceSHA256, _ = adcashevidence.SplitCreditConfirmationFingerprint(a.SplitCreditConfirmationClaims)
		return splitCreditEvidenceFixture{evidenceFixture: newEvidence(r.PublisherRemittanceReference), publisher: func(context.Context, adcashevidence.Lookup) (adcashevidence.SplitRemittance, error) {
			calls.Add(1)
			if !concurrent.Load() && pool.Stat().AcquiredConns() != 0 {
				t.Error("publisher lookup held the sole database connection")
			}
			return p, nil
		},
			account: func(context.Context, adcashevidence.Lookup) (adcashevidence.SplitCreditConfirmation, error) {
				calls.Add(1)
				if !concurrent.Load() && pool.Stat().AcquiredConns() != 0 {
					t.Error("account lookup held the sole database connection")
				}
				return a, nil
			}}
	}
	r := newRequest("split-a")
	reader := build(r, 70000, 120000, now.Add(-4*time.Hour), []adcashevidence.NettingDeduction{{OriginalRemittanceReference: "original-a", Reference: "correction-a", AmountMinor: 40000, FinalizedAt: now.Add(-6 * time.Hour)},
		{OriginalRemittanceReference: "original-b", Reference: "correction-b", AmountMinor: 10000, FinalizedAt: now.Add(-6 * time.Hour)}})
	service := NewService(pool, reader)
	if err := service.ReadySplitCredits(ctx); err != nil || calls.Load() != 0 {
		t.Fatal("readiness contacted sources or refused owner capability", err, calls.Load())
	}
	if err := NewService(owner, reader).ReadySplitCredits(ctx); !errors.Is(err, ErrForbidden) {
		t.Fatal("owner pool accepted runtime readiness", err)
	}
	state := func() string {
		var value string
		if err := root.QueryRow(ctx, `SELECT jsonb_build_object('headers',(SELECT jsonb_agg(to_jsonb(h) ORDER BY change_id) FROM configuration.advertising_split_credit_settlements h),
 'credits',(SELECT jsonb_agg(to_jsonb(c) ORDER BY settlement_change_id,transfer_reference) FROM configuration.advertising_split_bank_credits c),
 'recoveries',(SELECT jsonb_agg(to_jsonb(d) ORDER BY settlement_change_id,reference) FROM configuration.advertising_split_credit_recoveries d),
 'capacity',(SELECT jsonb_agg(to_jsonb(b) ORDER BY change_id) FROM configuration.advertising_cash_change_claims b),
 'claims',(SELECT jsonb_agg(to_jsonb(s) ORDER BY authority_id,reference) FROM configuration.advertising_cash_source_claims s))::text`).Scan(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	empty := state()
	assertUnchanged := func(t *testing.T, before string) {
		t.Helper()
		if state() != before {
			t.Fatal("failed or repeated split settlement changed accounting")
		}
	}
	t.Run("current guard blocks source lookup", func(t *testing.T) {
		if _, err := service.ApplySplitCredits(ctx, r, denied, guard); !errors.Is(err, ErrForbidden) || calls.Load() != 0 {
			t.Fatal(err, calls.Load())
		}
		assertUnchanged(t, empty)
	})
	t.Run("finalizer and post-finalizer authority roll back every effect", func(t *testing.T) {
		if _, err := service.ApplySplitCredits(ctx, r, guard, denied); !errors.Is(err, ErrForbidden) {
			t.Fatal(err)
		}
		assertUnchanged(t, empty)
		var authorized atomic.Bool
		authorized.Store(true)
		check := func(context.Context, pgx.Tx) error {
			if !authorized.Load() {
				return ErrForbidden
			}
			return nil
		}
		if _, err := service.ApplySplitCredits(ctx, r, check, func(context.Context, pgx.Tx) error { authorized.Store(false); return nil }); !errors.Is(err, ErrForbidden) {
			t.Fatal(err)
		}
		assertUnchanged(t, empty)
	})
	t.Run("source hash and transfer mapping are revalidated before writes", func(t *testing.T) {
		for _, mode := range []string{"publisher hash", "account hash", "same total different allocation", "missing credit", "publisher outage", "account outage"} {
			t.Run(mode, func(t *testing.T) {
				bad := reader
				bad.publisher = func(c context.Context, l adcashevidence.Lookup) (adcashevidence.SplitRemittance, error) {
					v, err := reader.publisher(c, l)
					if mode == "publisher hash" {
						v.EvidenceSHA256 = strings.Repeat("0", 64)
					}
					if mode == "publisher outage" {
						err = adcashevidence.ErrUnavailable
					}
					return v, err
				}
				bad.account = func(c context.Context, l adcashevidence.Lookup) (adcashevidence.SplitCreditConfirmation, error) {
					v, err := reader.account(c, l)
					v.Credits = append([]adcashevidence.SplitCredit(nil), v.Credits...)
					switch mode {
					case "account hash":
						v.EvidenceSHA256 = strings.Repeat("0", 64)
					case "same total different allocation":
						v.Credits[0].AmountMinor++
						v.Credits[1].AmountMinor--
						v.EvidenceSHA256, _ = adcashevidence.SplitCreditConfirmationFingerprint(v.SplitCreditConfirmationClaims)
					case "missing credit":
						v.Credits = v.Credits[:1]
					case "account outage":
						err = adcashevidence.ErrUnavailable
					}
					return v, err
				}
				_, err := NewService(pool, bad).ApplySplitCredits(ctx, r, guard, guard)
				if !errors.Is(err, ErrEvidence) && !errors.Is(err, ErrUnavailable) {
					t.Fatal(mode, err)
				}
				assertUnchanged(t, empty)
			})
		}
	})
	t.Run("readiness requires restricted grants and every immutable fence", func(t *testing.T) {
		for _, missing := range []string{"insert grant", "credit fence", "publication"} {
			t.Run(missing, func(t *testing.T) {
				remove, restore := `REVOKE INSERT ON configuration.advertising_split_credit_settlements FROM planext4u_admin_runtime`, `GRANT INSERT ON configuration.advertising_split_credit_settlements TO planext4u_admin_runtime`
				if missing == "credit fence" {
					remove = `ALTER TABLE configuration.advertising_split_bank_credits DISABLE TRIGGER advertising_split_bank_immutable`
					restore = `ALTER TABLE configuration.advertising_split_bank_credits ENABLE TRIGGER advertising_split_bank_immutable`
				}
				if missing == "publication" {
					remove = `ALTER TABLE configuration.advertising_split_credit_settlements DISABLE TRIGGER advertising_split_credit_publish`
					restore = `ALTER TABLE configuration.advertising_split_credit_settlements ENABLE TRIGGER advertising_split_credit_publish`
				}
				if _, err := root.Exec(ctx, remove); err != nil {
					t.Fatal(err)
				}
				defer func() {
					if _, err := root.Exec(ctx, restore); err != nil {
						t.Error(err)
					}
				}()
				if err := service.ReadySplitCredits(ctx); !errors.Is(err, ErrForbidden) {
					t.Fatal(err)
				}
				if _, err := service.ApplySplitCredits(ctx, r, guard, guard); !errors.Is(err, ErrForbidden) {
					t.Fatal(err)
				}
				assertUnchanged(t, empty)
			})
		}
	})
	var first SplitCreditReceipt
	t.Run("concurrent exact approvals commit one complete settlement", func(t *testing.T) {
		concurrent.Store(true)
		defer concurrent.Store(false)
		var mu sync.Mutex
		var finalizations atomic.Int64
		var group sync.WaitGroup
		for range 6 {
			group.Add(1)
			go func() {
				defer group.Done()
				receipt, err := service.ApplySplitCredits(ctx, r, guard, func(context.Context, pgx.Tx) error { finalizations.Add(1); return nil })
				if err != nil {
					t.Error(err)
					return
				}
				mu.Lock()
				defer mu.Unlock()
				if first.ChangeID == "" {
					first = receipt
				} else if !reflect.DeepEqual(first, receipt) {
					t.Error("exact approvals returned different retained receipts")
				}
			}()
		}
		group.Wait()
		if first.ChangeID != r.ChangeID || first.CashAmountMinor != 70000 || first.GrossAmountMinor != 120000 || len(first.Credits) != 2 || finalizations.Load() != 1 {
			t.Fatal(first, finalizations.Load())
		}
	})
	committed := state()
	t.Run("committed recovery survives authority outage but requires current guard", func(t *testing.T) {
		outage := reader
		outage.publisher = func(context.Context, adcashevidence.Lookup) (adcashevidence.SplitRemittance, error) {
			t.Error("committed replay contacted publisher")
			return adcashevidence.SplitRemittance{}, adcashevidence.ErrUnavailable
		}
		outage.account = func(context.Context, adcashevidence.Lookup) (adcashevidence.SplitCreditConfirmation, error) {
			t.Error("committed replay contacted bank")
			return adcashevidence.SplitCreditConfirmation{}, adcashevidence.ErrUnavailable
		}
		got, err := NewService(pool, outage).ApplySplitCredits(ctx, r, guard, denied)
		if err != nil || !reflect.DeepEqual(got, first) {
			t.Fatal(got, err)
		}
		if _, err := NewService(pool, outage).ApplySplitCredits(ctx, r, denied, guard); !errors.Is(err, ErrForbidden) {
			t.Fatal(err)
		}
		changed := r
		changed.Reason += " changed"
		if _, err := NewService(pool, outage).ApplySplitCredits(ctx, changed, guard, guard); !errors.Is(err, ErrConflict) {
			t.Fatal(err)
		}
		assertUnchanged(t, committed)
	})
	t.Run("source identities are globally claimed across scopes and formats", func(t *testing.T) {
		for _, mode := range []string{"publisher reference", "bank credit", "transfer reference", "account confirmation", "cross tenant"} {
			t.Run(mode, func(t *testing.T) {
				request := newRequest("reuse-" + strings.ReplaceAll(mode, " ", "-"))
				if mode == "publisher reference" {
					request.PublisherRemittanceReference = r.PublisherRemittanceReference
				}
				if mode == "account confirmation" {
					request.AccountConfirmationReference = r.AccountConfirmationReference
				}
				if mode == "cross tenant" {
					request.TenantID = uuid.NewString()
					request.PublisherRemittanceReference = r.PublisherRemittanceReference
				}
				e := build(request, 100, 100, now.Add(-2*time.Hour), []adcashevidence.NettingDeduction{})
				p, _ := e.publisher(ctx, adcashevidence.Lookup{})
				a, _ := e.account(ctx, adcashevidence.Lookup{})
				if mode == "bank credit" {
					a.Credits[0].BankMovementReference = first.Credits[0].BankMovementReference
				}
				if mode == "transfer reference" {
					p.Transfers[0].Reference = first.Transfers[0].Reference
					a.Credits[0].TransferReference = p.Transfers[0].Reference
				}
				p.EvidenceSHA256, _ = adcashevidence.SplitRemittanceFingerprint(p.SplitRemittanceClaims)
				a.PublisherEvidenceSHA256 = p.EvidenceSHA256
				a.EvidenceSHA256, _ = adcashevidence.SplitCreditConfirmationFingerprint(a.SplitCreditConfirmationClaims)
				e.publisher = func(context.Context, adcashevidence.Lookup) (adcashevidence.SplitRemittance, error) { return p, nil }
				e.account = func(context.Context, adcashevidence.Lookup) (adcashevidence.SplitCreditConfirmation, error) {
					return a, nil
				}
				if _, err := NewService(pool, e).ApplySplitCredits(ctx, request, guard, guard); !errors.Is(err, ErrConflict) {
					t.Fatal(mode, err)
				}
				assertUnchanged(t, committed)
			})
		}
		cashRequest := plain(newRequest("ordinary-credit-reuse"))
		cashRequest.BankMovementReference = first.Credits[0].BankMovementReference
		if _, err := NewService(pool, newEvidence(cashRequest.RemittanceReference)).Apply(ctx, cashRequest, guard, guard); !errors.Is(err, ErrConflict) {
			t.Fatal("ordinary credit reused split cash", err)
		}
		assertUnchanged(t, committed)
	})
	t.Run("over recovery cannot consume previous earnings", func(t *testing.T) {
		request := newRequest("over-recovery")
		e := build(request, 100, 60101, now.Add(-2*time.Hour), []adcashevidence.NettingDeduction{{OriginalRemittanceReference: "original-a", Reference: "over-correction", AmountMinor: 60001, FinalizedAt: now.Add(-3 * time.Hour)}})
		if _, err := NewService(pool, e).ApplySplitCredits(ctx, request, guard, guard); !errors.Is(err, ErrEvidence) {
			t.Fatal(err)
		}
		assertUnchanged(t, committed)
	})
	t.Run("owner validation refuses altered raw evidence and immutable writes", func(t *testing.T) {
		for _, mutation := range []string{`jsonb_set(publisher_claims,'{transfers,0,amount_minor}','1')`, `jsonb_set(account_claims,'{credits,0,amount_minor}','1')`, `jsonb_set(account_claims,'{credits,1,bank_movement_reference}',account_claims#>'{credits,0,bank_movement_reference}')`, `jsonb_set(publisher_claims,'{deductions}','[]')`} {
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			publisherExpr, accountExpr := "publisher_claims", "account_claims"
			if strings.Contains(mutation, "jsonb_set(publisher") {
				publisherExpr = mutation
			} else {
				accountExpr = mutation
			}
			_, err = tx.Exec(ctx, `INSERT INTO configuration.advertising_split_credit_settlements(change_id,tenant_id,country_code,provider,publisher_id,settlement_account_id,requested_by,approved_by,request_sha256,publisher_authority_id,publisher_reference,publisher_evidence_sha256,publisher_finalized_at,account_authority_id,account_reference,account_evidence_sha256,account_finalized_at,currency,cash_amount_minor,gross_amount_minor,publisher_claims,account_claims)
 SELECT $1,tenant_id,country_code,provider,publisher_id,settlement_account_id,requested_by,approved_by,request_sha256,publisher_authority_id,publisher_reference,publisher_evidence_sha256,publisher_finalized_at,account_authority_id,account_reference,account_evidence_sha256,account_finalized_at,currency,cash_amount_minor,gross_amount_minor,`+publisherExpr+`,`+accountExpr+` FROM configuration.advertising_split_credit_settlements WHERE change_id=$2`, newRequest("sql-altered").ChangeID, r.ChangeID)
			var pg *pgconn.PgError
			if !errors.As(err, &pg) || pg.Code != "23514" {
				t.Error("raw inconsistent split evidence escaped owner check", err)
			}
			tx.Rollback(ctx)
		}
		for _, statement := range []string{`UPDATE configuration.advertising_split_credit_settlements SET cash_amount_minor=cash_amount_minor+1`, `DELETE FROM configuration.advertising_split_bank_credits`, `TRUNCATE configuration.advertising_split_credit_recoveries`} {
			if _, err := owner.Exec(ctx, statement); err == nil {
				t.Fatal("immutable split facts changed", statement)
			}
		}
		assertUnchanged(t, committed)
	})
	secondRequest := newRequest("split-b")
	secondReader := build(secondRequest, 30000, 50000, now.Add(-2*time.Hour), []adcashevidence.NettingDeduction{{OriginalRemittanceReference: r.PublisherRemittanceReference, Reference: "split-a-correction", AmountMinor: 20000, FinalizedAt: now.Add(-3 * time.Hour)}})
	second, err := NewService(pool, secondReader).ApplySplitCredits(ctx, secondRequest, guard, guard)
	if err != nil || second.CashAmountMinor != 30000 {
		t.Fatal(second, err)
	}
	positive := plain(newRequest("later-positive"))
	net := nettingEvidenceFixture{evidenceFixture: newEvidence(positive.RemittanceReference)}
	net.movement = func(_ context.Context, l adcashevidence.Lookup) (adcashevidence.BankMovement, error) {
		return adcashevidence.BankMovement{Scope: l.Scope, AuthorityID: "bank-source", Reference: l.Reference, RemittanceAuthorityID: "publisher-source", RemittanceReference: positive.RemittanceReference, Currency: "INR", AmountMinor: 25000, SettledAt: now.Add(-15 * time.Minute), ObservedAt: now, EvidenceSHA256: strings.Repeat("b", 64)}, nil
	}
	net.netting = func(_ context.Context, l adcashevidence.Lookup) (adcashevidence.NettedRemittance, error) {
		v := adcashevidence.NettedRemittance{NettedRemittanceClaims: adcashevidence.NettedRemittanceClaims{Scope: l.Scope, AuthorityID: "publisher-source", Reference: l.Reference, Currency: "INR", AmountMinor: 25000, GrossAmountMinor: 35000,
			Deductions: []adcashevidence.NettingDeduction{{OriginalRemittanceReference: secondRequest.PublisherRemittanceReference, Reference: "split-b-later-correction", AmountMinor: 10000, FinalizedAt: now.Add(-time.Hour)}}, FinalizedAt: now.Add(-30 * time.Minute)}, ObservedAt: now}
		v.EvidenceSHA256, _ = adcashevidence.NettedRemittanceFingerprint(v.NettedRemittanceClaims)
		return v, nil
	}
	if _, err := NewService(pool, net).ApplyNettedDeposit(ctx, positive, guard, guard); err != nil {
		t.Fatal("later real bank netting could not correct split-original earnings", err)
	}
	t.Run("actual cash conservation and one source per parent", func(t *testing.T) {
		var completeGeography bool
		if err := root.QueryRow(ctx, `SELECT to_regprocedure('configuration.advertising_split_credit_source(text)') IS NOT NULL`).Scan(&completeGeography); err != nil {
			t.Fatal(err)
		}
		var actual, remaining int64
		var headers, credits, ordinary int
		if err := root.QueryRow(ctx, `SELECT (SELECT COALESCE(sum(amount_minor),0) FROM configuration.advertising_cash_receipts)+(SELECT COALESCE(sum(amount_minor),0) FROM configuration.advertising_split_bank_credits),
 (SELECT sum(remaining_minor) FROM configuration.advertising_cash_receipt_balances),(SELECT count(*) FROM configuration.advertising_split_credit_settlements),(SELECT count(*) FROM configuration.advertising_split_bank_credits),(SELECT count(*) FROM configuration.advertising_cash_receipts)`).Scan(&actual, &remaining, &headers, &credits, &ordinary); err != nil || actual != 275000 || remaining != actual || headers != 2 || credits != 4 || ordinary != 3 {
			t.Fatal("split cash duplicated revenue or manufactured a bank movement", actual, remaining, headers, credits, ordinary, err)
		}
		var after string
		if err := root.QueryRow(ctx, `SELECT jsonb_agg(to_jsonb(r) ORDER BY change_id)::text FROM configuration.advertising_cash_receipts r WHERE change_id=ANY($1)`, seedIDs).Scan(&after); err != nil || after != protectedCash {
			t.Fatal("original cash facts changed", err)
		}
		for _, id := range []string{r.ChangeID, secondRequest.ChangeID, positive.ChangeID, seedIDs[0]} {
			var unsupported bool
			var eligible bool
			if err := root.QueryRow(ctx, `SELECT configuration.advertising_recovery_facts($1,'IN',$2)?'unsupported',(SELECT cash_current FROM configuration.advertising_geographic_status WHERE original_change_id=$2)`, base.TenantID, id).Scan(&unsupported, &eligible); err != nil || unsupported == completeGeography || eligible {
				t.Fatal("split-related source recognized without an explicit complete geographic proof", id, unsupported, eligible, err)
			}
		}
	})
	t.Run("read-only split history binds cursors and current authority", func(t *testing.T) {
		read := NewService(pool, nil)
		if err := read.ReadyRead(ctx); err != nil {
			t.Fatal(err)
		}
		page, err := read.ListSplitCredits(ctx, base.TenantID, "IN", "", 1, guard)
		if err != nil || len(page) != 1 || page[0].ChangeID != second.ChangeID || page[0].CashAmountMinor != 30000 || page[0].GrossAmountMinor != 50000 || page[0].RemainingMinor != 40000 || page[0].CreditCount != 2 {
			t.Fatal("split summary lost exact cash/earnings", page, err)
		}
		older, err := read.ListSplitCredits(ctx, base.TenantID, "IN", page[0].ChangeID, 1, guard)
		if err != nil || len(older) != 1 || older[0].ChangeID != first.ChangeID || older[0].RemainingMinor != 100000 {
			t.Fatal("split cursor skipped original header", older, err)
		}
		if end, err := read.ListSplitCredits(ctx, base.TenantID, "IN", older[0].ChangeID, 1, guard); err != nil || len(end) != 0 {
			t.Fatal(end, err)
		}
		if _, err := read.ListSplitCredits(ctx, base.TenantID, "IN", seedIDs[0], 1, guard); !errors.Is(err, ErrInvalid) {
			t.Fatal("ordinary receipt cursor crossed into split history", err)
		}
		if items, err := read.ListSplitCredits(ctx, uuid.NewString(), "IN", "", 100, guard); err != nil || len(items) != 0 {
			t.Fatal("foreign split summary readable", items, err)
		}
		r := SplitCreditHistoryRequest{TenantID: base.TenantID, CountryCode: "IN", SettlementChangeID: first.ChangeID, Limit: 1}
		credits, err := read.ListSplitBankCredits(ctx, r, guard)
		if err != nil || len(credits) != 1 {
			t.Fatal(credits, err)
		}
		r.BeforeID = credits[0].ID
		rest, err := read.ListSplitBankCredits(ctx, r, guard)
		if err != nil || len(rest) != 1 || credits[0].ID == rest[0].ID || credits[0].AmountMinor+rest[0].AmountMinor != first.CashAmountMinor {
			t.Fatal("actual credit cursor lost or duplicated bank money", credits, rest, err)
		}
		r.BeforeID = rest[0].ID
		if end, err := read.ListSplitBankCredits(ctx, r, guard); err != nil || len(end) != 0 {
			t.Fatal(end, err)
		}
		r.SettlementChangeID = second.ChangeID
		if _, err := read.ListSplitBankCredits(ctx, r, guard); !errors.Is(err, ErrInvalid) {
			t.Fatal("credit cursor belongs to another settlement", err)
		}
		r.BeforeID = ""
		r.TenantID = uuid.NewString()
		if _, err := read.ListSplitBankCredits(ctx, r, guard); !errors.Is(err, ErrNotFound) {
			t.Fatal("foreign bank inventory disclosed", err)
		}
		for _, kind := range []string{"summary", "credit"} {
			calls := 0
			withdraw := func(context.Context, pgx.Tx) error {
				calls++
				if calls == 2 {
					return ErrForbidden
				}
				return nil
			}
			var err error
			if kind == "summary" {
				_, err = read.ListSplitCredits(ctx, base.TenantID, "IN", "", 10, withdraw)
			} else {
				_, err = read.ListSplitBankCredits(ctx, SplitCreditHistoryRequest{TenantID: base.TenantID, CountryCode: "IN", SettlementChangeID: first.ChangeID, Limit: 10}, withdraw)
			}
			if !errors.Is(err, ErrForbidden) || calls != 2 {
				t.Fatal("history skipped final authorization", kind, calls, err)
			}
		}
		lines, err := read.ListNetting(ctx, NettingHistoryRequest{TenantID: base.TenantID, CountryCode: "IN", ReceiptChangeID: first.ChangeID, Direction: NettingIncoming, Limit: 100}, guard)
		if err != nil || len(lines) != 2 {
			t.Fatal("split corrections omitted from unified history", lines, err)
		}
		for _, line := range lines {
			if line.SettlementKind != "SPLIT_CREDIT_SETTLEMENT" {
				t.Fatal("split correction labelled as a bank debit", line)
			}
		}
	})
	t.Run("used history refuses destructive downgrade", func(t *testing.T) {
		tx, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		_, err = tx.Exec(ctx, migration.Down)
		var pg *pgconn.PgError
		if !errors.As(err, &pg) || pg.Code != "23514" {
			t.Fatal("used split-credit history was removable", err)
		}
	})
	// Retained evidence is serializable without treating the confirmation as a
	// bank movement; downstream operator presentation is added independently.
	if _, err := json.Marshal(first); err != nil {
		t.Fatal(err)
	}
}
