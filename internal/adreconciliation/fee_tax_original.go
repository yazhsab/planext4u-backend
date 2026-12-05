package adreconciliation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/adcashevidence"
)

// feeTaxOriginal is an internal snapshot of an already accepted original. It
// cannot be supplied by an operator or used as a new credit. Full timestamps in
// the signed fee statement must reconstruct the hashes accepted for this exact
// original, including nanoseconds absent from PostgreSQL display metadata.
type feeTaxOriginal struct {
	scope         adcashevidence.Scope
	currency      string
	source        adcashevidence.FeeTaxSource
	recordedAt    time.Time
	publisherRaw  []byte
	accountRaw    []byte
	nettingSHA256 *string
}

// readFeeTaxOriginal performs no external I/O or writes. The eventual approval
// transaction must repeat this read under the cohort and franchise locks; this
// snapshot is not a substitute for the owner migration's independent fence.
func readFeeTaxOriginal(ctx context.Context, tx pgx.Tx, originalID string, scope adcashevidence.Scope) (feeTaxOriginal, error) {
	var result feeTaxOriginal
	if !ValidChangeID(originalID) || !scope.Valid() || !validScope(scope.TenantID, scope.CountryCode) || scope.CountryCode != "IN" {
		return result, ErrInvalid
	}
	if err := splitCreditDebitReady(ctx, tx); err != nil {
		return result, err
	}
	result.scope = scope
	err := tx.QueryRow(ctx, `SELECT r.currency,
 CASE WHEN r.receipt_kind='CASH_CREDIT' THEN CASE WHEN c.netting_evidence_sha256 IS NULL THEN 'CASH_RECEIPT' ELSE 'NETTED_DEPOSIT' END ELSE r.receipt_kind END,
 r.publisher_authority_id,r.publisher_reference,r.publisher_evidence_sha256,
 r.account_authority_id,r.account_reference,r.account_evidence_sha256,
 r.cash_amount_minor,r.gross_amount_minor,
 CASE WHEN r.receipt_kind='SPLIT_CREDIT_SETTLEMENT' THEN jsonb_array_length(s.account_claims->'credits')::bigint WHEN r.receipt_kind='ZERO_CASH_SETTLEMENT' THEN 0 ELSE 1 END,
 r.publisher_finalized_at,r.account_finalized_at,r.recorded_at,
 CASE r.receipt_kind WHEN 'CASH_CREDIT' THEN n.claims WHEN 'ZERO_CASH_SETTLEMENT' THEN z.publisher_claims ELSE s.publisher_claims END,
 CASE r.receipt_kind WHEN 'ZERO_CASH_SETTLEMENT' THEN z.account_claims WHEN 'SPLIT_CREDIT_SETTLEMENT' THEN s.account_claims END,
 c.netting_evidence_sha256
 FROM configuration.advertising_accounting_receipts r
 LEFT JOIN configuration.advertising_cash_receipts c ON c.change_id=r.change_id
 LEFT JOIN configuration.advertising_cash_nettings n ON n.change_id=r.change_id
 LEFT JOIN configuration.advertising_zero_cash_settlements z ON z.change_id=r.change_id
 LEFT JOIN configuration.advertising_split_credit_settlements s ON s.change_id=r.change_id
 WHERE r.change_id=$1 AND r.tenant_id=$2 AND r.country_code=$3 AND r.provider=$4 AND r.publisher_id=$5 AND r.settlement_account_id=$6`,
		originalID, scope.TenantID, scope.CountryCode, scope.Provider, scope.PublisherID, scope.SettlementAccountID).Scan(
		&result.currency, &result.source.Kind, &result.source.PublisherAuthorityID, &result.source.PublisherReference, &result.source.PublisherEvidenceSHA256,
		&result.source.AccountAuthorityID, &result.source.AccountReference, &result.source.AccountEvidenceSHA256,
		&result.source.CashAmountMinor, &result.source.AccountingAmountMinor, &result.source.CreditCount,
		&result.source.PublisherFinalizedAt, &result.source.AccountFinalizedAt, &result.recordedAt,
		&result.publisherRaw, &result.accountRaw, &result.nettingSHA256)
	if errors.Is(err, pgx.ErrNoRows) {
		return feeTaxOriginal{}, ErrEvidence
	}
	if err != nil {
		return feeTaxOriginal{}, err
	}
	var healthy bool
	err = tx.QueryRow(ctx, `SELECT recovery IS NOT NULL
 AND NOT COALESCE((recovery->>'unsupported')::boolean,false)
 AND NOT COALESCE((debits->>'unsupported')::boolean,false)
 FROM (SELECT configuration.advertising_recovery_facts($1,$2,$3) AS recovery,
 configuration.advertising_split_credit_debit_facts($1,$2,$3) AS debits OFFSET 0) facts`, scope.TenantID, scope.CountryCode, originalID).Scan(&healthy)
	if err != nil {
		return feeTaxOriginal{}, err
	}
	if !healthy {
		return feeTaxOriginal{}, ErrEvidence
	}
	return result, nil
}

func (o feeTaxOriginal) matches(statement adcashevidence.FeeTaxStatementClaims) bool {
	if _, err := statement.Totals(); err != nil || statement.Scope != o.scope || statement.Currency != o.currency || o.currency != "INR" {
		return false
	}
	s := statement.Original
	if !s.PublisherFinalizedAt.Truncate(time.Microsecond).Equal(o.source.PublisherFinalizedAt) ||
		!s.AccountFinalizedAt.Truncate(time.Microsecond).Equal(o.source.AccountFinalizedAt) ||
		o.recordedAt.IsZero() || s.PublisherFinalizedAt.After(o.recordedAt) || s.AccountFinalizedAt.After(o.recordedAt) {
		return false
	}
	expected := o.source
	expected.PublisherFinalizedAt, expected.AccountFinalizedAt = s.PublisherFinalizedAt, s.AccountFinalizedAt
	// time.Time includes location internals; compare instants above and normalize
	// both before comparing the remaining source identity and accounting fields.
	expected.PublisherFinalizedAt, expected.AccountFinalizedAt = expected.PublisherFinalizedAt.UTC(), expected.AccountFinalizedAt.UTC()
	s.PublisherFinalizedAt, s.AccountFinalizedAt = s.PublisherFinalizedAt.UTC(), s.AccountFinalizedAt.UTC()
	if expected != s {
		return false
	}
	pl := adcashevidence.Lookup{Scope: o.scope, Reference: s.PublisherReference}
	al := adcashevidence.Lookup{Scope: o.scope, Reference: s.AccountReference}
	bank := adcashevidence.BankMovement{Scope: o.scope, AuthorityID: s.AccountAuthorityID, Reference: s.AccountReference,
		RemittanceAuthorityID: s.PublisherAuthorityID, RemittanceReference: s.PublisherReference, Currency: o.currency,
		AmountMinor: s.CashAmountMinor, SettledAt: s.AccountFinalizedAt, ObservedAt: o.recordedAt, EvidenceSHA256: s.AccountEvidenceSHA256}
	switch s.Kind {
	case "CASH_RECEIPT":
		if o.nettingSHA256 != nil || len(o.publisherRaw) != 0 || len(o.accountRaw) != 0 {
			return false
		}
		p := adcashevidence.Remittance{Scope: o.scope, AuthorityID: s.PublisherAuthorityID, Reference: s.PublisherReference, Currency: o.currency,
			AmountMinor: s.CashAmountMinor, FinalizedAt: s.PublisherFinalizedAt, ObservedAt: o.recordedAt, EvidenceSHA256: s.PublisherEvidenceSHA256}
		ph, pe := adcashevidence.RemittanceFingerprint(p)
		ah, ae := adcashevidence.BankMovementFingerprint(bank)
		return pe == nil && ae == nil && ph == p.EvidenceSHA256 && ah == bank.EvidenceSHA256 && p.ValidFor(pl) && bank.ValidFor(al)
	case "NETTED_DEPOSIT":
		var claims adcashevidence.NettedRemittanceClaims
		if o.nettingSHA256 == nil || *o.nettingSHA256 != s.PublisherEvidenceSHA256 || len(o.accountRaw) != 0 || !decodeOriginal(o.publisherRaw, &claims) {
			return false
		}
		p := adcashevidence.NettedRemittance{NettedRemittanceClaims: claims, ObservedAt: o.recordedAt, EvidenceSHA256: s.PublisherEvidenceSHA256}
		ph, pe := adcashevidence.NettedRemittanceFingerprint(claims)
		ah, ae := adcashevidence.BankMovementFingerprint(bank)
		return pe == nil && ae == nil && ph == p.EvidenceSHA256 && ah == bank.EvidenceSHA256 &&
			claims.AuthorityID == s.PublisherAuthorityID && claims.GrossAmountMinor == s.AccountingAmountMinor && claims.FinalizedAt.Equal(s.PublisherFinalizedAt) &&
			(adcashevidence.NettedDeposit{Remittance: p, Bank: bank}).ValidFor(pl, al)
	case "ZERO_CASH_SETTLEMENT":
		var pc adcashevidence.ZeroCashClaims
		var ac adcashevidence.NonCashConfirmationClaims
		if o.nettingSHA256 != nil || !decodeOriginal(o.publisherRaw, &pc) || !decodeOriginal(o.accountRaw, &ac) {
			return false
		}
		p := adcashevidence.ZeroCashSettlement{ZeroCashClaims: pc, ObservedAt: o.recordedAt, EvidenceSHA256: s.PublisherEvidenceSHA256}
		a := adcashevidence.NonCashConfirmation{NonCashConfirmationClaims: ac, ObservedAt: o.recordedAt, EvidenceSHA256: s.AccountEvidenceSHA256}
		ph, pe := adcashevidence.ZeroCashFingerprint(pc)
		ah, ae := adcashevidence.NonCashConfirmationFingerprint(ac)
		return pe == nil && ae == nil && ph == p.EvidenceSHA256 && ah == a.EvidenceSHA256 &&
			pc.AuthorityID == s.PublisherAuthorityID && ac.AuthorityID == s.AccountAuthorityID && pc.GrossAmountMinor == s.AccountingAmountMinor &&
			pc.FinalizedAt.Equal(s.PublisherFinalizedAt) && ac.FinalizedAt.Equal(s.AccountFinalizedAt) &&
			(adcashevidence.ConfirmedZeroCashSettlement{Publisher: p, Account: a}).ValidFor(pl, al)
	case "SPLIT_CREDIT_SETTLEMENT":
		var pc adcashevidence.SplitRemittanceClaims
		var ac adcashevidence.SplitCreditConfirmationClaims
		if o.nettingSHA256 != nil || !decodeOriginal(o.publisherRaw, &pc) || !decodeOriginal(o.accountRaw, &ac) {
			return false
		}
		p := adcashevidence.SplitRemittance{SplitRemittanceClaims: pc, ObservedAt: o.recordedAt, EvidenceSHA256: s.PublisherEvidenceSHA256}
		a := adcashevidence.SplitCreditConfirmation{SplitCreditConfirmationClaims: ac, ObservedAt: o.recordedAt, EvidenceSHA256: s.AccountEvidenceSHA256}
		ph, pe := adcashevidence.SplitRemittanceFingerprint(pc)
		ah, ae := adcashevidence.SplitCreditConfirmationFingerprint(ac)
		return pe == nil && ae == nil && ph == p.EvidenceSHA256 && ah == a.EvidenceSHA256 &&
			pc.AuthorityID == s.PublisherAuthorityID && ac.AuthorityID == s.AccountAuthorityID && pc.AmountMinor == s.CashAmountMinor &&
			pc.GrossAmountMinor == s.AccountingAmountMinor && int64(len(ac.Credits)) == s.CreditCount &&
			pc.FinalizedAt.Equal(s.PublisherFinalizedAt) && ac.FinalizedAt.Equal(s.AccountFinalizedAt) &&
			(adcashevidence.SplitDeposit{Publisher: p, Account: a}).ValidFor(pl, al)
	default:
		return false
	}
}

func decodeOriginal(raw []byte, target any) bool {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	return d.Decode(target) == nil && errors.Is(d.Decode(new(any)), io.EOF)
}
