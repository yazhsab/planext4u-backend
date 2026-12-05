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

func (s *Service) SupportsAdjustments() bool {
	if s == nil {
		return false
	}
	_, ok := s.reader.(adcashevidence.AdjustmentReader)
	return ok
}

// ApplyAdjustment appends an independently settled debit and finalizes the
// approval on one transaction. The original receipt remains immutable.
func (s *Service) ApplyAdjustment(ctx context.Context, req ApplyAdjustmentRequest, guard, finalize Guard) (Receipt, error) {
	if guard == nil || finalize == nil {
		return Receipt{}, ErrForbidden
	}
	if !req.ApplyRequest.valid() || !ValidChangeID(req.OriginalChangeID) || req.ChangeID == req.OriginalChangeID {
		return Receipt{}, ErrInvalid
	}
	if !s.SupportsAdjustments() || s.pool == nil {
		return Receipt{}, ErrUnavailable
	}
	sum := sha256.Sum256([]byte("advertising-cash-adjustment/v1\n" + req.OriginalChangeID + "\n" + requestFingerprint(req.ApplyRequest)))
	fingerprint := hex.EncodeToString(sum[:])
	receipt, original, found, err := s.adjustmentPreflight(ctx, req, fingerprint, guard)
	if err != nil || found {
		return receipt, err
	}
	publisher, bank, err := s.readAdjustmentEvidence(ctx, req, original)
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
	receipt, _, err = scanReceipt(tx.QueryRow(ctx, `INSERT INTO configuration.advertising_cash_adjustments
		(change_id, tenant_id, country_code, provider, publisher_id, settlement_account_id,
		 requested_by, approved_by, remittance_authority_id, remittance_reference, remittance_evidence_sha256,
		 remittance_finalized_at, bank_authority_id, bank_movement_reference, bank_evidence_sha256, bank_settled_at,
		 currency, amount_minor, request_sha256, original_change_id)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20)
		ON CONFLICT DO NOTHING RETURNING `+receiptColumns,
		req.ChangeID, req.TenantID, req.CountryCode, req.Provider, req.PublisherID, req.SettlementAccountID,
		req.RequestedBy, req.ApprovedBy, publisher.AuthorityID, publisher.Reference, publisher.EvidenceSHA256, publisher.FinalizedAt,
		bank.AuthorityID, bank.Reference, bank.EvidenceSHA256, bank.SettledAt, publisher.Currency, publisher.AmountMinor,
		fingerprint, req.OriginalChangeID), false)
	if errors.Is(err, pgx.ErrNoRows) {
		if err = guard(ctx, tx); err != nil {
			return Receipt{}, err
		}
		receipt, found, err = findAdjustment(ctx, tx, req, fingerprint)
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

func (s *Service) adjustmentPreflight(ctx context.Context, req ApplyAdjustmentRequest, fingerprint string, guard Guard) (Receipt, Receipt, bool, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadOnly})
	if err != nil {
		return Receipt{}, Receipt{}, false, err
	}
	defer tx.Rollback(ctx)
	if err = guard(ctx, tx); err != nil {
		return Receipt{}, Receipt{}, false, err
	}
	receipt, found, err := findAdjustment(ctx, tx, req, fingerprint)
	if found || err != nil {
		return receipt, Receipt{}, found, err
	}
	original, _, err := scanReceipt(tx.QueryRow(ctx, `SELECT `+receiptColumns+`
		FROM configuration.advertising_cash_receipts WHERE change_id=$1 AND tenant_id=$2 AND country_code=$3
		AND provider=$4 AND publisher_id=$5 AND settlement_account_id=$6`,
		req.OriginalChangeID, req.TenantID, req.CountryCode, req.Provider, req.PublisherID, req.SettlementAccountID), false)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrEvidence
	}
	if err == nil {
		err = tx.QueryRow(ctx, `SELECT gross_amount_minor-cash_amount_minor
			FROM configuration.advertising_cash_accounting_balances WHERE original_change_id=$1`, original.ChangeID).Scan(&original.NettedInAmountMinor)
	}
	return Receipt{}, original, false, err
}

func findAdjustment(ctx context.Context, tx pgx.Tx, req ApplyAdjustmentRequest, fingerprint string) (Receipt, bool, error) {
	receipt, recorded, err := scanReceipt(tx.QueryRow(ctx, `SELECT `+receiptColumns+`
		FROM configuration.advertising_cash_adjustments WHERE change_id=$1 AND tenant_id=$2 AND country_code=$3`,
		req.ChangeID, req.TenantID, req.CountryCode), false)
	if errors.Is(err, pgx.ErrNoRows) {
		return Receipt{}, false, nil
	}
	if err != nil {
		return Receipt{}, false, err
	}
	if recorded != fingerprint {
		return Receipt{}, false, ErrConflict
	}
	return receipt, true, nil
}

func (s *Service) readAdjustmentEvidence(ctx context.Context, req ApplyAdjustmentRequest, original Receipt) (adcashevidence.PublisherAdjustment, adcashevidence.BankDebit, error) {
	var noPublisher adcashevidence.PublisherAdjustment
	var noBank adcashevidence.BankDebit
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	reader := s.reader.(adcashevidence.AdjustmentReader)
	publisherLookup := adcashevidence.Lookup{Scope: req.scope(), Reference: req.RemittanceReference}
	publisher, err := reader.ReadPublisherAdjustment(ctx, publisherLookup)
	if err != nil {
		return noPublisher, noBank, evidenceError(err)
	}
	if !publisher.ValidFor(publisherLookup) || publisher.AuthorityID != original.RemittanceAuthorityID ||
		publisher.OriginalRemittanceReference != original.RemittanceReference || publisher.Currency != original.Currency ||
		publisher.AmountMinor > original.AmountMinor+original.NettedInAmountMinor || publisher.FinalizedAt.Before(original.RemittanceFinalizedAt) {
		return noPublisher, noBank, ErrEvidence
	}
	bankLookup := adcashevidence.Lookup{Scope: req.scope(), Reference: req.BankMovementReference}
	bank, err := reader.ReadBankDebit(ctx, bankLookup)
	if err != nil {
		return noPublisher, noBank, evidenceError(err)
	}
	if !bank.ValidFor(bankLookup) || bank.AuthorityID != original.BankAuthorityID || bank.RemittanceAuthorityID != publisher.AuthorityID ||
		bank.OriginalBankMovementReference != original.BankMovementReference || bank.RemittanceReference != publisher.Reference ||
		bank.Currency != publisher.Currency || bank.AmountMinor != publisher.AmountMinor || bank.SettledAt.Before(original.BankSettledAt) {
		return noPublisher, noBank, ErrEvidence
	}
	return publisher, bank, nil
}

// ListAdjustments returns debits for one original credit in the live scope.
// An empty result only represents a verified, accessible original receipt.
func (s *Service) ListAdjustments(ctx context.Context, tenantID, countryCode, originalChangeID, beforeChangeID string, limit int, guard Guard) ([]Receipt, error) {
	if guard == nil {
		return nil, ErrForbidden
	}
	if !validScope(tenantID, countryCode) || !ValidChangeID(originalChangeID) || limit < 1 || limit > 100 ||
		(beforeChangeID != "" && !ValidChangeID(beforeChangeID)) {
		return nil, ErrInvalid
	}
	if s == nil || s.pool == nil {
		return nil, ErrUnavailable
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if err = guard(ctx, tx); err != nil {
		return nil, err
	}
	var originalExists bool
	if err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM configuration.advertising_cash_receipts
		WHERE tenant_id=$1 AND country_code=$2 AND change_id=$3)`, tenantID, countryCode, originalChangeID).Scan(&originalExists); err != nil {
		return nil, err
	}
	if !originalExists {
		return nil, ErrNotFound
	}
	var beforeRecordedAt *time.Time
	if beforeChangeID != "" {
		var at time.Time
		err = tx.QueryRow(ctx, `SELECT recorded_at FROM configuration.advertising_cash_adjustments
			WHERE tenant_id=$1 AND country_code=$2 AND original_change_id=$3 AND change_id=$4`,
			tenantID, countryCode, originalChangeID, beforeChangeID).Scan(&at)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrInvalid
		}
		if err != nil {
			return nil, err
		}
		beforeRecordedAt = &at
	}
	rows, err := tx.Query(ctx, `SELECT `+receiptColumns+` FROM configuration.advertising_cash_adjustments
		WHERE tenant_id=$1 AND country_code=$2 AND original_change_id=$3 AND ($4::timestamptz IS NULL OR (recorded_at, change_id) < ($4, $5))
		ORDER BY recorded_at DESC, change_id DESC LIMIT $6`, tenantID, countryCode, originalChangeID, beforeRecordedAt, beforeChangeID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	receipts := make([]Receipt, 0, limit)
	for rows.Next() {
		receipt, _, scanErr := scanReceipt(rows, false)
		if scanErr != nil {
			return nil, scanErr
		}
		receipts = append(receipts, receipt)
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
