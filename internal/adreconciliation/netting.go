package adreconciliation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/adcashevidence"
)

type NettedReceipt struct {
	Receipt
	GrossAmountMinor int64                             `json:"gross_amount_minor"`
	Deductions       []adcashevidence.NettingDeduction `json:"deductions"`
}

func (s *Service) SupportsNetting() bool {
	if s == nil {
		return false
	}
	_, ok := s.reader.(adcashevidence.NettingReader)
	return ok
}

func (s *Service) ReadyNetting(ctx context.Context) error {
	if !s.SupportsNetting() || s.pool == nil {
		return ErrUnavailable
	}
	if err := s.Ready(ctx); err != nil {
		return err
	}
	return nettingReady(ctx, s.pool)
}

func nettingReady(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) error {
	var ready bool
	err := db.QueryRow(ctx, `SELECT current_user='planext4u_admin_runtime'
		AND has_table_privilege('configuration.advertising_cash_nettings','SELECT')
		AND has_table_privilege('configuration.advertising_cash_nettings','INSERT')
		AND NOT has_table_privilege('configuration.advertising_cash_nettings','UPDATE,DELETE,TRUNCATE,TRIGGER')
		AND NOT has_any_column_privilege('configuration.advertising_cash_nettings','UPDATE')
		AND has_table_privilege('configuration.advertising_cash_netting_deductions','SELECT')
		AND NOT has_table_privilege('configuration.advertising_cash_netting_deductions','INSERT,UPDATE,DELETE,TRUNCATE,TRIGGER')
		AND has_table_privilege('configuration.advertising_cash_accounting_balances','SELECT')
		AND (SELECT count(*)=8 FROM pg_trigger WHERE NOT tgisinternal AND tgenabled IN('O','A') AND (
		 (tgrelid='configuration.advertising_cash_receipts'::regclass AND (
		  tgname='advertising_cash_credit_scope' AND tgtype=7 AND tgfoid=to_regprocedure('configuration.lock_advertising_cash_credit_scope()') OR
		  tgname='advertising_cash_netting_atomic' AND tgtype=5 AND tgdeferrable AND tginitdeferred AND tgfoid=to_regprocedure('configuration.require_advertising_cash_netting_evidence()'))) OR
		 (tgrelid='configuration.advertising_cash_nettings'::regclass AND (
		  tgname='advertising_cash_netting_validate' AND tgtype=7 AND tgfoid=to_regprocedure('configuration.validate_advertising_cash_netting()') OR
		  tgname='advertising_cash_netting_publish' AND tgtype=5 AND tgfoid=to_regprocedure('configuration.publish_advertising_cash_netting()') OR
		  tgname='advertising_cash_nettings_immutable' AND tgtype=27 AND tgfoid=to_regprocedure('configuration.advertising_evidence_immutable()') OR
		  tgname='advertising_cash_nettings_no_truncate' AND tgtype=34 AND tgfoid=to_regprocedure('configuration.advertising_evidence_immutable()'))) OR
		 (tgrelid='configuration.advertising_cash_netting_deductions'::regclass AND (
		  tgname='advertising_cash_netting_deductions_immutable' AND tgtype=27 AND tgfoid=to_regprocedure('configuration.advertising_evidence_immutable()') OR
		  tgname='advertising_cash_netting_deductions_no_truncate' AND tgtype=34 AND tgfoid=to_regprocedure('configuration.advertising_evidence_immutable()')))))`).Scan(&ready)
	if err != nil {
		return err
	}
	if !ready {
		return ErrForbidden
	}
	var zeroCashInstalled bool
	if err := db.QueryRow(ctx, `SELECT to_regclass('configuration.advertising_zero_cash_settlements') IS NOT NULL`).Scan(&zeroCashInstalled); err != nil {
		return err
	}
	if zeroCashInstalled {
		return zeroCashReady(ctx, db)
	}
	return nil
}

func findNettedReceipt(ctx context.Context, tx pgx.Tx, req ApplyRequest, fingerprint string) (NettedReceipt, bool, error) {
	receipt, found, err := findReceipt(ctx, tx, req, fingerprint)
	if err != nil || !found {
		return NettedReceipt{}, found, err
	}
	var raw []byte
	err = tx.QueryRow(ctx, `SELECT claims FROM configuration.advertising_cash_nettings WHERE change_id=$1`, receipt.ChangeID).Scan(&raw)
	if err != nil {
		return NettedReceipt{}, false, err
	}
	var claims adcashevidence.NettedRemittanceClaims
	if json.Unmarshal(raw, &claims) != nil {
		return NettedReceipt{}, false, ErrEvidence
	}
	receipt.NettedInAmountMinor = claims.GrossAmountMinor - receipt.AmountMinor
	return NettedReceipt{receipt, claims.GrossAmountMinor, claims.Deductions}, true, nil
}

func (s *Service) nettingPreflight(ctx context.Context, req ApplyRequest, fingerprint string, guard Guard) (NettedReceipt, bool, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return NettedReceipt{}, false, err
	}
	defer tx.Rollback(ctx)
	if err = guard(ctx, tx); err != nil {
		return NettedReceipt{}, false, err
	}
	return findNettedReceipt(ctx, tx, req, fingerprint)
}

// ApplyNettedDeposit atomically records the actual bank credit, publisher
// recoveries against prior scoped receipts and approval. It never creates a bank
// debit. Geographic recognition requires a protocol that binds these recoveries;
// the source projection keeps affected records ineligible until that is present.
func (s *Service) ApplyNettedDeposit(ctx context.Context, req ApplyRequest, guard, finalize Guard) (NettedReceipt, error) {
	if guard == nil || finalize == nil {
		return NettedReceipt{}, ErrForbidden
	}
	if !req.valid() || !ValidChangeID(req.ChangeID) || req.CountryCode != "IN" {
		return NettedReceipt{}, ErrInvalid
	}
	if !s.SupportsNetting() || s.pool == nil {
		return NettedReceipt{}, ErrUnavailable
	}
	sum := sha256.Sum256([]byte("advertising-cash-netting/v1\n" + requestFingerprint(req)))
	fingerprint := hex.EncodeToString(sum[:])
	saved, found, err := s.nettingPreflight(ctx, req, fingerprint, guard)
	if err != nil || found {
		return saved, err
	}
	// Both source calls happen outside all owner transactions and locks.
	evidenceCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	rLookup := adcashevidence.Lookup{Scope: req.scope(), Reference: req.RemittanceReference}
	bLookup := adcashevidence.Lookup{Scope: req.scope(), Reference: req.BankMovementReference}
	publisher, err := s.reader.(adcashevidence.NettingReader).ReadNettedRemittance(evidenceCtx, rLookup)
	if err != nil {
		return NettedReceipt{}, evidenceError(err)
	}
	if !publisher.ValidFor(rLookup) {
		return NettedReceipt{}, ErrEvidence
	}
	bank, err := s.reader.ReadBankMovement(evidenceCtx, bLookup)
	if err != nil {
		return NettedReceipt{}, evidenceError(err)
	}
	if !(adcashevidence.NettedDeposit{Remittance: publisher, Bank: bank}).ValidFor(rLookup, bLookup) {
		return NettedReceipt{}, ErrEvidence
	}
	claims := publisher.CanonicalClaims()
	digest, err := adcashevidence.NettedRemittanceFingerprint(claims)
	if err != nil || digest != publisher.EvidenceSHA256 {
		return NettedReceipt{}, ErrEvidence
	}
	raw, err := json.Marshal(claims)
	if err != nil {
		return NettedReceipt{}, ErrEvidence
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return NettedReceipt{}, err
	}
	defer tx.Rollback(ctx)
	if err = guard(ctx, tx); err != nil {
		return NettedReceipt{}, err
	}
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended('advertising-netting-geography-v1',0))`); err != nil {
		return NettedReceipt{}, err
	}
	if err = nettingReady(ctx, tx); err != nil {
		return NettedReceipt{}, err
	}
	receipt, _, err := scanReceipt(tx.QueryRow(ctx, `INSERT INTO configuration.advertising_cash_receipts
		(change_id,tenant_id,country_code,provider,publisher_id,settlement_account_id,requested_by,approved_by,
		remittance_authority_id,remittance_reference,remittance_evidence_sha256,remittance_finalized_at,
		bank_authority_id,bank_movement_reference,bank_evidence_sha256,bank_settled_at,currency,amount_minor,request_sha256,netting_evidence_sha256)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$11)
		ON CONFLICT DO NOTHING RETURNING `+receiptColumns,
		req.ChangeID, req.TenantID, req.CountryCode, req.Provider, req.PublisherID, req.SettlementAccountID, req.RequestedBy, req.ApprovedBy,
		publisher.AuthorityID, publisher.Reference, publisher.EvidenceSHA256, publisher.FinalizedAt,
		bank.AuthorityID, bank.Reference, bank.EvidenceSHA256, bank.SettledAt, publisher.Currency, publisher.AmountMinor, fingerprint), false)
	if errors.Is(err, pgx.ErrNoRows) {
		if err = guard(ctx, tx); err != nil {
			return NettedReceipt{}, err
		}
		result, found, err := findNettedReceipt(ctx, tx, req, fingerprint)
		if err == nil && !found {
			err = ErrConflict
		}
		return result, err
	}
	if err != nil {
		return NettedReceipt{}, cashWriteError(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO configuration.advertising_cash_nettings(change_id,evidence_sha256,claims) VALUES($1,$2,$3)`,
		req.ChangeID, publisher.EvidenceSHA256, raw); err != nil {
		return NettedReceipt{}, cashWriteError(err)
	}
	if err = finalize(ctx, tx); err != nil {
		return NettedReceipt{}, err
	}
	if err = guard(ctx, tx); err != nil {
		return NettedReceipt{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return NettedReceipt{}, cashWriteError(err)
	}
	receipt.NettedInAmountMinor = publisher.GrossAmountMinor - receipt.AmountMinor
	return NettedReceipt{receipt, publisher.GrossAmountMinor, claims.Deductions}, nil
}
