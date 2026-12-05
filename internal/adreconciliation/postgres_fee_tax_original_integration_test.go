//go:build integration

package adreconciliation

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/adcashevidence"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
)

type feeOriginalEvidenceFixture struct {
	original feeTaxOriginal
	claims   adcashevidence.FeeTaxStatementClaims
}

func (f feeOriginalEvidenceFixture) ReadRemittance(_ context.Context, l adcashevidence.Lookup) (adcashevidence.Remittance, error) {
	s := f.claims.Original
	return adcashevidence.Remittance{Scope: l.Scope, AuthorityID: s.PublisherAuthorityID, Reference: l.Reference, Currency: "INR", AmountMinor: s.CashAmountMinor,
		FinalizedAt: s.PublisherFinalizedAt, ObservedAt: f.original.recordedAt, EvidenceSHA256: s.PublisherEvidenceSHA256}, nil
}
func (f feeOriginalEvidenceFixture) ReadBankMovement(_ context.Context, l adcashevidence.Lookup) (adcashevidence.BankMovement, error) {
	s := f.claims.Original
	return adcashevidence.BankMovement{Scope: l.Scope, AuthorityID: s.AccountAuthorityID, Reference: l.Reference, Currency: "INR", AmountMinor: s.CashAmountMinor,
		RemittanceAuthorityID: s.PublisherAuthorityID, RemittanceReference: s.PublisherReference, SettledAt: s.AccountFinalizedAt, ObservedAt: f.original.recordedAt, EvidenceSHA256: s.AccountEvidenceSHA256}, nil
}
func (f feeOriginalEvidenceFixture) ReadNettedRemittance(context.Context, adcashevidence.Lookup) (adcashevidence.NettedRemittance, error) {
	var c adcashevidence.NettedRemittanceClaims
	if !decodeOriginal(f.original.publisherRaw, &c) {
		return adcashevidence.NettedRemittance{}, adcashevidence.ErrUnavailable
	}
	return adcashevidence.NettedRemittance{NettedRemittanceClaims: c, ObservedAt: f.original.recordedAt, EvidenceSHA256: f.claims.Original.PublisherEvidenceSHA256}, nil
}
func (f feeOriginalEvidenceFixture) ReadZeroCashSettlement(context.Context, adcashevidence.Lookup) (adcashevidence.ZeroCashSettlement, error) {
	var c adcashevidence.ZeroCashClaims
	if !decodeOriginal(f.original.publisherRaw, &c) {
		return adcashevidence.ZeroCashSettlement{}, adcashevidence.ErrUnavailable
	}
	return adcashevidence.ZeroCashSettlement{ZeroCashClaims: c, ObservedAt: f.original.recordedAt, EvidenceSHA256: f.claims.Original.PublisherEvidenceSHA256}, nil
}
func (f feeOriginalEvidenceFixture) ReadNonCashConfirmation(context.Context, adcashevidence.Lookup) (adcashevidence.NonCashConfirmation, error) {
	var c adcashevidence.NonCashConfirmationClaims
	if !decodeOriginal(f.original.accountRaw, &c) {
		return adcashevidence.NonCashConfirmation{}, adcashevidence.ErrUnavailable
	}
	return adcashevidence.NonCashConfirmation{NonCashConfirmationClaims: c, ObservedAt: f.original.recordedAt, EvidenceSHA256: f.claims.Original.AccountEvidenceSHA256}, nil
}
func (f feeOriginalEvidenceFixture) ReadSplitRemittance(context.Context, adcashevidence.Lookup) (adcashevidence.SplitRemittance, error) {
	var c adcashevidence.SplitRemittanceClaims
	if !decodeOriginal(f.original.publisherRaw, &c) {
		return adcashevidence.SplitRemittance{}, adcashevidence.ErrUnavailable
	}
	return adcashevidence.SplitRemittance{SplitRemittanceClaims: c, ObservedAt: f.original.recordedAt, EvidenceSHA256: f.claims.Original.PublisherEvidenceSHA256}, nil
}
func (f feeOriginalEvidenceFixture) ReadSplitCreditConfirmation(context.Context, adcashevidence.Lookup) (adcashevidence.SplitCreditConfirmation, error) {
	var c adcashevidence.SplitCreditConfirmationClaims
	if !decodeOriginal(f.original.accountRaw, &c) {
		return adcashevidence.SplitCreditConfirmation{}, adcashevidence.ErrUnavailable
	}
	return adcashevidence.SplitCreditConfirmation{SplitCreditConfirmationClaims: c, ObservedAt: f.original.recordedAt, EvidenceSHA256: f.claims.Original.AccountEvidenceSHA256}, nil
}

func TestPostgresAdvertisingFeeTaxOriginalBinding(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "ADVERTISING_FEE_TAX_ORIGINAL_DATABASE_TEST_URL")
	pool := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_runtime")
	guard := func(context.Context, pgx.Tx) error { return nil }
	newID := func() string { return "change-" + strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "") }
	o, s := feeOriginalFixture(t, "CASH_RECEIPT")
	base := ApplyRequest{TenantID: s.Scope.TenantID, CountryCode: "IN", Provider: s.Scope.Provider, PublisherID: s.Scope.PublisherID, SettlementAccountID: s.Scope.SettlementAccountID,
		RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Verify exact original fee and tax evidence"}
	// Establish correction capacity through the real restricted credit API.
	previous := base
	previous.ChangeID, previous.RemittanceReference, previous.BankMovementReference = newID(), "previous-original", "previous-bank"
	prior := newEvidence(previous.RemittanceReference)
	prior.remittance = func(l adcashevidence.Lookup) (adcashevidence.Remittance, error) {
		v := adcashevidence.Remittance{Scope: l.Scope, AuthorityID: "publisher-source", Reference: l.Reference, Currency: "INR", AmountMinor: 100000,
			FinalizedAt: s.Original.PublisherFinalizedAt.Add(-3 * time.Hour), ObservedAt: o.recordedAt}
		h, err := adcashevidence.RemittanceFingerprint(v)
		v.EvidenceSHA256 = h
		return v, err
	}
	prior.movement = func(_ context.Context, l adcashevidence.Lookup) (adcashevidence.BankMovement, error) {
		v := adcashevidence.BankMovement{Scope: l.Scope, AuthorityID: "bank-source", Reference: l.Reference, RemittanceAuthorityID: "publisher-source", RemittanceReference: previous.RemittanceReference,
			Currency: "INR", AmountMinor: 100000, SettledAt: s.Original.PublisherFinalizedAt.Add(-2 * time.Hour), ObservedAt: o.recordedAt}
		h, err := adcashevidence.BankMovementFingerprint(v)
		v.EvidenceSHA256 = h
		return v, err
	}
	if _, err := NewService(pool, prior).Apply(ctx, previous, guard, guard); err != nil {
		t.Fatal("previous actual receipt", err)
	}
	for _, kind := range []string{"CASH_RECEIPT", "NETTED_DEPOSIT", "ZERO_CASH_SETTLEMENT", "SPLIT_CREDIT_SETTLEMENT"} {
		t.Run(kind, func(t *testing.T) {
			o, statement := feeOriginalFixture(t, kind)
			source := statement.Original
			svc := NewService(pool, feeOriginalEvidenceFixture{original: o, claims: statement})
			req := base
			req.ChangeID, req.RemittanceReference, req.BankMovementReference = newID(), source.PublisherReference, source.AccountReference
			var err error
			switch kind {
			case "CASH_RECEIPT":
				_, err = svc.Apply(ctx, req, guard, guard)
			case "NETTED_DEPOSIT":
				_, err = svc.ApplyNettedDeposit(ctx, req, guard, guard)
			case "ZERO_CASH_SETTLEMENT":
				_, err = svc.ApplyZeroCash(ctx, ZeroCashRequest{ChangeID: req.ChangeID, TenantID: req.TenantID, CountryCode: req.CountryCode,
					Provider: req.Provider, PublisherID: req.PublisherID, SettlementAccountID: req.SettlementAccountID,
					RequestedBy: req.RequestedBy, ApprovedBy: req.ApprovedBy, Reason: req.Reason,
					PublisherSettlementReference: req.RemittanceReference, AccountConfirmationReference: req.BankMovementReference}, guard, guard)
			case "SPLIT_CREDIT_SETTLEMENT":
				_, err = svc.ApplySplitCredits(ctx, SplitCreditRequest{ChangeID: req.ChangeID, TenantID: req.TenantID, CountryCode: req.CountryCode,
					Provider: req.Provider, PublisherID: req.PublisherID, SettlementAccountID: req.SettlementAccountID,
					RequestedBy: req.RequestedBy, ApprovedBy: req.ApprovedBy, Reason: req.Reason,
					PublisherRemittanceReference: req.RemittanceReference, AccountConfirmationReference: req.BankMovementReference}, guard, guard)
			}
			if err != nil {
				t.Fatal("actual accepted original", err)
			}
			tx, err := pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			loaded, err := readFeeTaxOriginal(ctx, tx, req.ChangeID, statement.Scope)
			if err != nil || !loaded.matches(statement) {
				t.Fatal("exact actual accepted original", err)
			}
			t.Run("display metadata retains exact proof", func(t *testing.T) {
				if loaded.source.PublisherFinalizedAt.Nanosecond()%1000 != 0 || loaded.source.AccountFinalizedAt.Nanosecond()%1000 != 0 {
					t.Fatal("not exercising PostgreSQL precision")
				}
				bad := statement
				bad.Original.PublisherFinalizedAt = loaded.source.PublisherFinalizedAt
				if loaded.matches(bad) {
					t.Fatal("truncated publisher proof accepted")
				}
				bad = statement
				bad.Original.AccountFinalizedAt = loaded.source.AccountFinalizedAt
				if loaded.matches(bad) {
					t.Fatal("truncated account proof accepted")
				}
			})
			for _, foreign := range []struct {
				name string
				edit func(*adcashevidence.Scope)
			}{
				{"tenant", func(s *adcashevidence.Scope) { s.TenantID = uuid.NewString() }},
				{"provider", func(s *adcashevidence.Scope) { s.Provider = "OTHER" }},
				{"publisher", func(s *adcashevidence.Scope) { s.PublisherID = "publisher-other" }},
				{"account", func(s *adcashevidence.Scope) { s.SettlementAccountID = "account-other" }},
			} {
				t.Run("foreign/"+foreign.name, func(t *testing.T) {
					scope := statement.Scope
					foreign.edit(&scope)
					if _, err := readFeeTaxOriginal(ctx, tx, req.ChangeID, scope); !errors.Is(err, ErrEvidence) {
						t.Fatal("foreign original disclosed", err)
					}
				})
			}
			t.Run("foreign market", func(t *testing.T) {
				scope := statement.Scope
				scope.CountryCode = "NG"
				if _, err := readFeeTaxOriginal(ctx, tx, req.ChangeID, scope); !errors.Is(err, ErrInvalid) {
					t.Fatal("foreign market accepted", err)
				}
			})
			t.Run("missing original", func(t *testing.T) {
				if _, err := readFeeTaxOriginal(ctx, tx, newID(), statement.Scope); !errors.Is(err, ErrEvidence) {
					t.Fatal("missing original accepted", err)
				}
			})
			if err := tx.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			t.Run("owner fence missing", func(t *testing.T) {
				damage, err := root.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer damage.Rollback(ctx)
				if _, err := damage.Exec(ctx, `ALTER TABLE configuration.advertising_split_credit_adjustments DISABLE TRIGGER advertising_split_debit_validate; SET LOCAL ROLE planext4u_admin_runtime`); err != nil {
					t.Fatal(err)
				}
				if _, err := readFeeTaxOriginal(ctx, damage, req.ChangeID, statement.Scope); !errors.Is(err, ErrForbidden) {
					t.Fatal("missing owner protection accepted", err)
				}
			})
			t.Run("tampered accepted proof", func(t *testing.T) {
				damage, err := root.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer damage.Rollback(ctx)
				if _, err := damage.Exec(ctx, `SET LOCAL session_replication_role=replica`); err != nil {
					t.Fatal(err)
				}
				query := `UPDATE configuration.advertising_cash_receipts SET remittance_evidence_sha256=$2 WHERE change_id=$1`
				if kind == "ZERO_CASH_SETTLEMENT" {
					query = `UPDATE configuration.advertising_zero_cash_settlements SET publisher_evidence_sha256=$2 WHERE change_id=$1`
				}
				if kind == "SPLIT_CREDIT_SETTLEMENT" {
					query = `UPDATE configuration.advertising_split_credit_settlements SET publisher_evidence_sha256=$2 WHERE change_id=$1`
				}
				if _, err := damage.Exec(ctx, query, req.ChangeID, strings.Repeat("e", 64)); err != nil {
					t.Fatal(err)
				}
				if _, err := damage.Exec(ctx, `SET LOCAL session_replication_role=origin; SET LOCAL ROLE planext4u_admin_runtime`); err != nil {
					t.Fatal(err)
				}
				bad, err := readFeeTaxOriginal(ctx, damage, req.ChangeID, statement.Scope)
				if err != nil && !errors.Is(err, ErrEvidence) {
					t.Fatal("unexpected proof validation error", err)
				}
				if err == nil && bad.matches(statement) {
					t.Fatal("tampered accepted proof accepted")
				}
			})
			if kind != "CASH_RECEIPT" {
				t.Run("missing recovery or credit inventory", func(t *testing.T) {
					damage, err := root.Begin(ctx)
					if err != nil {
						t.Fatal(err)
					}
					defer damage.Rollback(ctx)
					if _, err := damage.Exec(ctx, `SET LOCAL session_replication_role=replica`); err != nil {
						t.Fatal(err)
					}
					query := `DELETE FROM configuration.advertising_cash_netting_deductions WHERE netting_change_id=$1`
					if kind == "ZERO_CASH_SETTLEMENT" {
						query = `DELETE FROM configuration.advertising_zero_cash_recoveries WHERE settlement_change_id=$1`
					}
					if kind == "SPLIT_CREDIT_SETTLEMENT" {
						query = `DELETE FROM configuration.advertising_split_bank_credits WHERE settlement_change_id=$1`
					}
					if _, err := damage.Exec(ctx, query, req.ChangeID); err != nil {
						t.Fatal(err)
					}
					if _, err := damage.Exec(ctx, `SET LOCAL session_replication_role=origin; SET LOCAL ROLE planext4u_admin_runtime`); err != nil {
						t.Fatal(err)
					}
					if _, err := readFeeTaxOriginal(ctx, damage, req.ChangeID, statement.Scope); !errors.Is(err, ErrEvidence) {
						t.Fatal("incomplete history accepted", err)
					}
				})
			}
		})
	}
	var credits, nettings, zero, split, adjustments int
	if err := root.QueryRow(ctx, `SELECT (SELECT count(*) FROM configuration.advertising_cash_receipts), (SELECT count(*) FROM configuration.advertising_cash_nettings),
 (SELECT count(*) FROM configuration.advertising_zero_cash_settlements), (SELECT count(*) FROM configuration.advertising_split_credit_settlements),
 (SELECT count(*) FROM configuration.advertising_cash_adjustments)+(SELECT count(*) FROM configuration.advertising_split_credit_adjustments)`).Scan(&credits, &nettings, &zero, &split, &adjustments); err != nil {
		t.Fatal(err)
	}
	if credits != 3 || nettings != 1 || zero != 1 || split != 1 || adjustments != 0 {
		t.Fatal("source verification changed bank facts", credits, nettings, zero, split, adjustments)
	}
}
