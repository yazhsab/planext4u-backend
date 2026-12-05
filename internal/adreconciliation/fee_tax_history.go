package adreconciliation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/adcashevidence"
)

type FeeTaxHistoryRequest struct {
	TenantID, CountryCode, OriginalChangeID, BeforeChangeID string
	Limit                                                   int
}
type FeeTaxSummary struct {
	ChangeID, OriginalChangeID, Provider, Currency, PolicyID, RecognitionBasis                                       string
	Revision                                                                                                         int64
	GrossAmountMinor, CashAmountMinor, OriginalAccountingMinor, FeeExpenseMinor, TaxExpenseMinor, TaxReceivableMinor int64
	StatementFinalizedAt, ConfirmedAt, RecordedAt                                                                    time.Time
}
type FeeTaxHistory struct {
	CurrentRevision int64
	CurrentChangeID string
	Items           []FeeTaxSummary
}
type FeeTaxChargeSummary struct {
	ID, Kind, Treatment, TaxJurisdiction, DocumentID string
	AmountMinor                                      int64
	AssessedAt                                       time.Time
}

func feeTaxOpaqueID(changeID, reference string) string {
	h := sha256.Sum256([]byte(changeID + "\n" + reference))
	return hex.EncodeToString(h[:])
}

func feeTaxReadLocks(ctx context.Context, tx pgx.Tx, tenant, country string) error {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended('advertising-netting-geography-v1',0))`); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended('franchise:'||$1||':'||$2,0))`, tenant, country)
	return err
}

func (s *Service) ListFeeTax(ctx context.Context, r FeeTaxHistoryRequest, guard Guard) (FeeTaxHistory, error) {
	result := FeeTaxHistory{Items: []FeeTaxSummary{}}
	if guard == nil {
		return result, ErrForbidden
	}
	if !validScope(r.TenantID, r.CountryCode) || r.CountryCode != "IN" || !ValidChangeID(r.OriginalChangeID) || (r.BeforeChangeID != "" && !ValidChangeID(r.BeforeChangeID)) || r.Limit < 1 || r.Limit > 100 {
		return result, ErrInvalid
	}
	if s == nil || s.pool == nil {
		return result, ErrUnavailable
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return result, err
	}
	defer tx.Rollback(ctx)
	if err = guard(ctx, tx); err != nil {
		return result, err
	}
	if err = feeTaxReadLocks(ctx, tx, r.TenantID, r.CountryCode); err != nil {
		return result, err
	}
	if err = feeTaxReady(ctx, tx); err != nil {
		return result, err
	}
	var scope adcashevidence.Scope
	err = tx.QueryRow(ctx, `SELECT tenant_id::text,country_code,provider,publisher_id,settlement_account_id FROM configuration.advertising_accounting_receipts WHERE change_id=$1 AND tenant_id=$2 AND country_code=$3`, r.OriginalChangeID, r.TenantID, r.CountryCode).Scan(&scope.TenantID, &scope.CountryCode, &scope.Provider, &scope.PublisherID, &scope.SettlementAccountID)
	if errors.Is(err, pgx.ErrNoRows) {
		return result, ErrNotFound
	}
	if err != nil {
		return result, err
	}
	revision, head, err := currentFeeTax(ctx, tx, r.OriginalChangeID, scope)
	if err != nil {
		return result, err
	}
	result.CurrentRevision = revision
	if head != nil {
		result.CurrentChangeID = *head
	}
	before := int64(10001)
	if r.BeforeChangeID != "" {
		err = tx.QueryRow(ctx, `SELECT revision FROM configuration.advertising_fee_tax_statements WHERE change_id=$1 AND original_change_id=$2 AND tenant_id=$3 AND country_code=$4`, r.BeforeChangeID, r.OriginalChangeID, r.TenantID, r.CountryCode).Scan(&before)
		if errors.Is(err, pgx.ErrNoRows) {
			return result, ErrInvalid
		}
		if err != nil {
			return result, err
		}
	}
	rows, err := tx.Query(ctx, `SELECT `+feeTaxColumns+` FROM configuration.advertising_fee_tax_statements WHERE original_change_id=$1 AND tenant_id=$2 AND country_code=$3 AND revision<$4 ORDER BY revision DESC LIMIT $5`, r.OriginalChangeID, r.TenantID, r.CountryCode, before, r.Limit)
	if err != nil {
		return result, err
	}
	for rows.Next() {
		v, _, scanErr := scanFeeTax(rows)
		if scanErr != nil {
			rows.Close()
			return FeeTaxHistory{}, scanErr
		}
		result.Items = append(result.Items, FeeTaxSummary{ChangeID: v.ChangeID, OriginalChangeID: v.OriginalChangeID, Provider: v.Provider, Currency: v.Currency, PolicyID: feeTaxOpaqueID(v.ChangeID, v.AccountingPolicyReference), RecognitionBasis: v.RecognitionBasis, Revision: v.Revision,
			GrossAmountMinor: v.GrossAmountMinor, CashAmountMinor: v.CashAmountMinor, OriginalAccountingMinor: v.OriginalAccountingMinor, FeeExpenseMinor: v.FeeExpenseMinor, TaxExpenseMinor: v.TaxExpenseMinor, TaxReceivableMinor: v.TaxReceivableMinor, StatementFinalizedAt: v.StatementFinalizedAt, ConfirmedAt: v.ConfirmedAt, RecordedAt: v.RecordedAt})
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return FeeTaxHistory{}, err
	}
	if err = guard(ctx, tx); err != nil {
		return FeeTaxHistory{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return FeeTaxHistory{}, err
	}
	return result, nil
}

func (s *Service) ListFeeTaxCharges(ctx context.Context, tenant, country, changeID string, guard Guard) ([]FeeTaxChargeSummary, error) {
	if guard == nil {
		return nil, ErrForbidden
	}
	if !validScope(tenant, country) || country != "IN" || !ValidChangeID(changeID) {
		return nil, ErrInvalid
	}
	if s == nil || s.pool == nil {
		return nil, ErrUnavailable
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if err = guard(ctx, tx); err != nil {
		return nil, err
	}
	if err = feeTaxReadLocks(ctx, tx, tenant, country); err != nil {
		return nil, err
	}
	if err = feeTaxReady(ctx, tx); err != nil {
		return nil, err
	}
	var originalID string
	var raw []byte
	var scope adcashevidence.Scope
	err = tx.QueryRow(ctx, `SELECT original_change_id,statement_claims,tenant_id::text,country_code,provider,publisher_id,settlement_account_id FROM configuration.advertising_fee_tax_statements WHERE change_id=$1 AND tenant_id=$2 AND country_code=$3`, changeID, tenant, country).Scan(&originalID, &raw, &scope.TenantID, &scope.CountryCode, &scope.Provider, &scope.PublisherID, &scope.SettlementAccountID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if _, _, err = currentFeeTax(ctx, tx, originalID, scope); err != nil {
		return nil, err
	}
	var claims adcashevidence.FeeTaxStatementClaims
	if !decodeOriginal(raw, &claims) {
		return nil, ErrEvidence
	}
	if _, err := claims.Totals(); err != nil {
		return nil, ErrEvidence
	}
	result := make([]FeeTaxChargeSummary, 0, len(claims.Charges))
	for _, c := range claims.Charges {
		result = append(result, FeeTaxChargeSummary{ID: feeTaxOpaqueID(changeID, c.Reference), Kind: c.Kind, Treatment: c.Treatment, TaxJurisdiction: c.TaxJurisdiction, DocumentID: feeTaxOpaqueID(changeID, c.DocumentReference), AmountMinor: c.AmountMinor, AssessedAt: c.AssessedAt})
	}
	if err = guard(ctx, tx); err != nil {
		return nil, err
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}
	return result, nil
}
