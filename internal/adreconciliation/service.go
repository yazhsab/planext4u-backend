package adreconciliation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/adcashevidence"
)

type Service struct {
	pool   *pgxpool.Pool
	reader adcashevidence.Reader
}

func NewService(pool *pgxpool.Pool, reader adcashevidence.Reader) *Service {
	return &Service{pool: pool, reader: reader}
}

func (s *Service) Ready(ctx context.Context) error {
	if s == nil || s.reader == nil {
		return ErrUnavailable
	}
	return s.ready(ctx, true)
}

// ReadyRead checks the ledger independently of evidence bridge credentials.
func (s *Service) ReadyRead(ctx context.Context) error {
	return s.ready(ctx, false)
}

func (s *Service) ready(ctx context.Context, requireInsert bool) error {
	if s == nil || s.pool == nil {
		return ErrUnavailable
	}
	var allowed bool
	err := s.pool.QueryRow(ctx, `SELECT bool_and(
		has_table_privilege(current_user, table_name, 'SELECT') AND
		(NOT $1 OR has_table_privilege(current_user, table_name, 'INSERT')) AND
		NOT has_table_privilege(current_user, table_name, 'UPDATE,DELETE,TRUNCATE,TRIGGER') AND
		NOT has_any_column_privilege(current_user, table_name, 'UPDATE'))
		AND has_table_privilege(current_user, 'configuration.advertising_cash_receipt_balances', 'SELECT')
		AND has_table_privilege(current_user, 'configuration.advertising_cash_accounting_balances', 'SELECT')
		AND (NOT $1 OR EXISTS (SELECT FROM pg_catalog.pg_trigger
			WHERE tgrelid='configuration.advertising_cash_receipts'::regclass
			AND tgname='advertising_cash_credit_effective_time' AND tgenabled IN ('O','A') AND tgtype=7 AND NOT tgisinternal
			AND tgfoid=to_regprocedure('configuration.validate_advertising_cash_credit_time()')))
		FROM (VALUES ('configuration.advertising_cash_receipts'), ('configuration.advertising_cash_adjustments')) AS ledger(table_name)`, requireInsert).Scan(&allowed)
	if err != nil {
		return err
	}
	if !allowed {
		return ErrForbidden
	}
	if err := zeroCashAccessReady(ctx, s.pool, false); err != nil {
		return err
	}
	return splitCreditAccessReady(ctx, s.pool, false)
}

const receiptColumns = `change_id, tenant_id, country_code, provider, publisher_id, settlement_account_id,
	requested_by, approved_by, remittance_authority_id, remittance_reference, remittance_evidence_sha256,
	remittance_finalized_at, bank_authority_id, bank_movement_reference, bank_evidence_sha256, bank_settled_at,
	currency, amount_minor, recorded_at, request_sha256`

func scanReceipt(row interface{ Scan(...any) error }, withAdjustments bool, trailing ...any) (Receipt, string, error) {
	var r Receipt
	var requestSHA256 string
	columns := []any{&r.ChangeID, &r.TenantID, &r.CountryCode, &r.Provider, &r.PublisherID, &r.SettlementAccountID,
		&r.RequestedBy, &r.ApprovedBy, &r.RemittanceAuthorityID, &r.RemittanceReference, &r.RemittanceEvidenceSHA256,
		&r.RemittanceFinalizedAt, &r.BankAuthorityID, &r.BankMovementReference, &r.BankEvidenceSHA256, &r.BankSettledAt,
		&r.Currency, &r.AmountMinor, &r.RecordedAt, &requestSHA256}
	if withAdjustments {
		columns = append(columns, &r.AdjustedAmountMinor, &r.NettedInAmountMinor)
	}
	columns = append(columns, trailing...)
	err := row.Scan(columns...)
	return r, requestSHA256, err
}

func findReceipt(ctx context.Context, tx pgx.Tx, req ApplyRequest, fingerprint string) (Receipt, bool, error) {
	r, existing, err := scanReceipt(tx.QueryRow(ctx, `SELECT `+receiptColumns+`
		FROM configuration.advertising_cash_receipts WHERE change_id=$1 AND tenant_id=$2 AND country_code=$3`,
		req.ChangeID, req.TenantID, req.CountryCode), false)
	if errors.Is(err, pgx.ErrNoRows) {
		return Receipt{}, false, nil
	}
	if err != nil {
		return Receipt{}, false, err
	}
	if existing != fingerprint {
		return Receipt{}, false, ErrConflict
	}
	return r, true, nil
}

func requestFingerprint(r ApplyRequest) string {
	// A versioned, fixed field order keeps existing receipts replayable if
	// ApplyRequest gains fields for a separate future operation.
	body, _ := json.Marshal([]string{"advertising-cash-receipt/v1", r.ChangeID, r.TenantID, r.CountryCode,
		r.Provider, r.PublisherID, r.SettlementAccountID, r.RemittanceReference, r.BankMovementReference,
		r.RequestedBy, r.ApprovedBy, r.Reason})
	digest := sha256.Sum256(body)
	return hex.EncodeToString(digest[:])
}

func (s *Service) preflight(ctx context.Context, req ApplyRequest, fingerprint string, guard Guard) (Receipt, bool, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadOnly})
	if err != nil {
		return Receipt{}, false, err
	}
	defer tx.Rollback(ctx)
	if err = guard(ctx, tx); err != nil {
		return Receipt{}, false, err
	}
	return findReceipt(ctx, tx, req, fingerprint)
}

// Apply appends a verified receipt and the caller's approval finalization in
// one transaction. Exact replay returns the committed receipt under the live
// guard, including during an evidence authority outage.
func (s *Service) Apply(ctx context.Context, req ApplyRequest, guard, finalize Guard) (Receipt, error) {
	if guard == nil || finalize == nil {
		return Receipt{}, ErrForbidden
	}
	if !req.valid() {
		return Receipt{}, ErrInvalid
	}
	if s == nil || s.pool == nil || s.reader == nil {
		return Receipt{}, ErrUnavailable
	}
	fingerprint := requestFingerprint(req)
	receipt, found, err := s.preflight(ctx, req, fingerprint, guard)
	if found || err != nil {
		return receipt, err
	}

	// Both evidence calls happen after preflight releases the connection and
	// before obtaining the owner transaction or waiting on policy locks.
	r, b, err := s.readEvidence(ctx, req)
	if err != nil {
		return Receipt{}, err
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return Receipt{}, err
	}
	defer tx.Rollback(ctx)
	if err = guard(ctx, tx); err != nil {
		return Receipt{}, err
	}
	receipt, _, err = scanReceipt(tx.QueryRow(ctx, `INSERT INTO configuration.advertising_cash_receipts
		(change_id, tenant_id, country_code, provider, publisher_id, settlement_account_id,
		 requested_by, approved_by, remittance_authority_id, remittance_reference, remittance_evidence_sha256,
		 remittance_finalized_at, bank_authority_id, bank_movement_reference, bank_evidence_sha256, bank_settled_at,
		 currency, amount_minor, request_sha256)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19)
		ON CONFLICT DO NOTHING RETURNING `+receiptColumns,
		req.ChangeID, req.TenantID, req.CountryCode, req.Provider, req.PublisherID, req.SettlementAccountID,
		req.RequestedBy, req.ApprovedBy, r.AuthorityID, r.Reference, r.EvidenceSHA256, r.FinalizedAt,
		b.AuthorityID, b.Reference, b.EvidenceSHA256, b.SettledAt, r.Currency, r.AmountMinor, fingerprint), false)
	if errors.Is(err, pgx.ErrNoRows) {
		// Uniqueness can wait for another approval. Refresh the guard before
		// returning a previously committed receipt or a source conflict.
		if err = guard(ctx, tx); err != nil {
			return Receipt{}, err
		}
		receipt, found, err = findReceipt(ctx, tx, req, fingerprint)
		if !found && err == nil {
			return Receipt{}, ErrConflict
		}
		return receipt, err
	}
	if err != nil {
		return Receipt{}, cashWriteError(err)
	}
	if err = finalize(ctx, tx); err != nil {
		return Receipt{}, err
	}
	if err = guard(ctx, tx); err != nil {
		return Receipt{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return Receipt{}, err
	}
	return receipt, nil
}

func (s *Service) readEvidence(ctx context.Context, req ApplyRequest) (adcashevidence.Remittance, adcashevidence.BankMovement, error) {
	var noRemittance adcashevidence.Remittance
	var noMovement adcashevidence.BankMovement
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	scope := req.scope()
	rLookup := adcashevidence.Lookup{Scope: scope, Reference: req.RemittanceReference}
	r, err := s.reader.ReadRemittance(ctx, rLookup)
	if err != nil {
		return noRemittance, noMovement, evidenceError(err)
	}
	if !r.ValidFor(rLookup) {
		return noRemittance, noMovement, ErrEvidence
	}
	bLookup := adcashevidence.Lookup{Scope: scope, Reference: req.BankMovementReference}
	b, err := s.reader.ReadBankMovement(ctx, bLookup)
	if err != nil {
		return noRemittance, noMovement, evidenceError(err)
	}
	if !b.ValidFor(bLookup) || r.AuthorityID == b.AuthorityID || b.RemittanceAuthorityID != r.AuthorityID ||
		b.RemittanceReference != r.Reference || r.Currency != b.Currency || r.AmountMinor != b.AmountMinor {
		return noRemittance, noMovement, ErrEvidence
	}
	return r, b, nil
}

func evidenceError(err error) error {
	if errors.Is(err, adcashevidence.ErrDenied) || errors.Is(err, adcashevidence.ErrNotFound) {
		return ErrEvidence
	}
	return ErrUnavailable
}

func cashWriteError(err error) error {
	var pgError *pgconn.PgError
	if errors.As(err, &pgError) {
		switch pgError.Code {
		case "23505":
			return ErrConflict
		case "23514":
			return ErrEvidence
		}
	}
	return err
}

// List returns the newest receipts first and accepts a prior receipt's change
// ID as a cursor. The cursor must resolve in the same tenant and country.
func (s *Service) List(ctx context.Context, tenantID, countryCode, beforeChangeID string, limit int, guard Guard) ([]Receipt, error) {
	if guard == nil {
		return nil, ErrForbidden
	}
	if !validScope(tenantID, countryCode) || limit < 0 || limit > 100 ||
		(beforeChangeID != "" && !adcashevidence.ValidReference(beforeChangeID)) {
		return nil, ErrInvalid
	}
	if s == nil || s.pool == nil {
		return nil, ErrUnavailable
	}
	if limit == 0 {
		limit = 50
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if err = guard(ctx, tx); err != nil {
		return nil, err
	}
	var beforeRecordedAt *time.Time
	if beforeChangeID != "" {
		var at time.Time
		err = tx.QueryRow(ctx, `SELECT recorded_at FROM configuration.advertising_cash_receipts
			WHERE change_id=$1 AND tenant_id=$2 AND country_code=$3`, beforeChangeID, tenantID, countryCode).Scan(&at)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrInvalid
		}
		if err != nil {
			return nil, err
		}
		beforeRecordedAt = &at
	}
	rows, err := tx.Query(ctx, `SELECT `+receiptColumns+`, balance.gross_amount_minor-balance.remaining_minor,
		balance.gross_amount_minor-balance.cash_amount_minor
		FROM configuration.advertising_cash_receipts credit
		JOIN configuration.advertising_cash_accounting_balances balance ON balance.original_change_id=credit.change_id
		WHERE tenant_id=$1 AND country_code=$2 AND ($3::timestamptz IS NULL OR (recorded_at, change_id) < ($3, $4))
		ORDER BY recorded_at DESC, change_id DESC LIMIT $5`, tenantID, countryCode, beforeRecordedAt, beforeChangeID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	receipts := make([]Receipt, 0, limit)
	for rows.Next() {
		r, _, scanErr := scanReceipt(rows, true)
		if scanErr != nil {
			return nil, scanErr
		}
		receipts = append(receipts, r)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if err = guard(ctx, tx); err != nil {
		return nil, err
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}
	return receipts, nil
}
