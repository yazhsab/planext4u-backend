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

type SplitCreditAdjustmentReceipt struct {
	Receipt
	OriginalChangeID              string `json:"original_change_id"`
	OriginalTransferReference     string `json:"original_transfer_reference"`
	OriginalBankMovementReference string `json:"original_bank_movement_reference"`
}

func (s *Service) SupportsSplitCreditAdjustments() bool { return s.SupportsAdjustments() }

func (s *Service) ReadySplitCreditAdjustments(ctx context.Context) error {
	if s == nil || s.pool == nil || !s.SupportsSplitCreditAdjustments() {
		return ErrUnavailable
	}
	if err := s.Ready(ctx); err != nil {
		return err
	}
	return splitCreditDebitReady(ctx, s.pool)
}

func splitCreditDebitReady(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) error {
	var ready bool
	err := db.QueryRow(ctx, `SELECT current_user='planext4u_admin_runtime' AND configuration.advertising_split_credit_debits_ready()
 AND has_function_privilege(current_user,'configuration.advertising_split_credit_debit_facts(uuid,text,text)','EXECUTE')`).Scan(&ready)
	if err != nil {
		return err
	}
	if !ready {
		return ErrForbidden
	}
	return nil
}

func splitCreditAdjustmentFingerprint(r ApplyAdjustmentRequest) string {
	h := sha256.Sum256([]byte("advertising-split-credit-adjustment/v1\n" + r.OriginalChangeID + "\n" + requestFingerprint(r.ApplyRequest)))
	return hex.EncodeToString(h[:])
}

const splitCreditDebitColumns = receiptColumns + `,original_change_id,original_transfer_reference,original_bank_movement_reference`

func scanSplitCreditAdjustment(row interface{ Scan(...any) error }) (SplitCreditAdjustmentReceipt, string, error) {
	var result SplitCreditAdjustmentReceipt
	r, fp, err := scanReceipt(row, false, &result.OriginalChangeID, &result.OriginalTransferReference, &result.OriginalBankMovementReference)
	result.Receipt = r
	return result, fp, err
}

func findSplitCreditAdjustment(ctx context.Context, tx pgx.Tx, r ApplyAdjustmentRequest, fingerprint string) (SplitCreditAdjustmentReceipt, bool, error) {
	v, old, err := scanSplitCreditAdjustment(tx.QueryRow(ctx, `SELECT `+splitCreditDebitColumns+` FROM configuration.advertising_split_credit_adjustments WHERE change_id=$1 AND tenant_id=$2 AND country_code=$3`, r.ChangeID, r.TenantID, r.CountryCode))
	if errors.Is(err, pgx.ErrNoRows) {
		return SplitCreditAdjustmentReceipt{}, false, nil
	}
	if err != nil {
		return SplitCreditAdjustmentReceipt{}, false, err
	}
	if old != fingerprint {
		return SplitCreditAdjustmentReceipt{}, false, ErrConflict
	}
	return v, true, nil
}

type splitDebitOriginal struct {
	SplitCreditReceipt
	precisePublisherFinalizedAt time.Time
}

func (s *Service) splitCreditAdjustmentPreflight(ctx context.Context, r ApplyAdjustmentRequest, fingerprint string, guard Guard) (SplitCreditAdjustmentReceipt, splitDebitOriginal, bool, error) {
	var original splitDebitOriginal
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return SplitCreditAdjustmentReceipt{}, original, false, err
	}
	defer tx.Rollback(ctx)
	if err = guard(ctx, tx); err != nil {
		return SplitCreditAdjustmentReceipt{}, original, false, err
	}
	if err = splitCreditDebitReady(ctx, tx); err != nil {
		return SplitCreditAdjustmentReceipt{}, original, false, err
	}
	v, found, err := findSplitCreditAdjustment(ctx, tx, r, fingerprint)
	if found || err != nil {
		if err == nil {
			err = guard(ctx, tx)
		}
		return v, original, found, err
	}
	original.SplitCreditReceipt, _, err = scanSplitCredit(tx.QueryRow(ctx, `SELECT `+splitCreditColumns+` FROM configuration.advertising_split_credit_settlements
 WHERE change_id=$1 AND tenant_id=$2 AND country_code=$3 AND provider=$4 AND publisher_id=$5 AND settlement_account_id=$6
 AND configuration.advertising_split_credit_source(change_id) IS NOT NULL`, r.OriginalChangeID, r.TenantID, r.CountryCode, r.Provider, r.PublisherID, r.SettlementAccountID))
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrEvidence
	}
	if err != nil {
		return SplitCreditAdjustmentReceipt{}, original, false, err
	}
	var precise string
	if err = tx.QueryRow(ctx, `SELECT publisher_claims->>'finalized_at' FROM configuration.advertising_split_credit_settlements WHERE change_id=$1`, r.OriginalChangeID).Scan(&precise); err != nil {
		return SplitCreditAdjustmentReceipt{}, original, false, err
	}
	original.precisePublisherFinalizedAt, err = time.Parse(time.RFC3339Nano, precise)
	if err != nil {
		return SplitCreditAdjustmentReceipt{}, original, false, ErrEvidence
	}
	return SplitCreditAdjustmentReceipt{}, original, false, nil
}

// ApplySplitCreditAdjustment appends one independently settled physical debit
// against one real child credit. It never treats the parent's confirmation as a
// bank movement. Parent and child capacities, global evidence occupancy and the
// supplied approval/audit finalizer commit on the same guarded transaction.
func (s *Service) ApplySplitCreditAdjustment(ctx context.Context, r ApplyAdjustmentRequest, guard, finalize Guard) (SplitCreditAdjustmentReceipt, error) {
	if guard == nil || finalize == nil {
		return SplitCreditAdjustmentReceipt{}, ErrForbidden
	}
	if !r.ApplyRequest.valid() || r.CountryCode != "IN" || !ValidChangeID(r.ChangeID) || !ValidChangeID(r.OriginalChangeID) || r.ChangeID == r.OriginalChangeID {
		return SplitCreditAdjustmentReceipt{}, ErrInvalid
	}
	if s == nil || s.pool == nil || !s.SupportsSplitCreditAdjustments() {
		return SplitCreditAdjustmentReceipt{}, ErrUnavailable
	}
	fingerprint := splitCreditAdjustmentFingerprint(r)
	existing, original, found, err := s.splitCreditAdjustmentPreflight(ctx, r, fingerprint, guard)
	if err != nil || found {
		return existing, err
	}
	evidenceCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	reader := s.reader.(adcashevidence.AdjustmentReader)
	pl := adcashevidence.Lookup{Scope: r.scope(), Reference: r.RemittanceReference}
	p, err := reader.ReadPublisherAdjustment(evidenceCtx, pl)
	if err != nil {
		return SplitCreditAdjustmentReceipt{}, evidenceError(err)
	}
	if !p.ValidFor(pl) || p.AuthorityID != original.PublisherAuthorityID || p.OriginalRemittanceReference != original.PublisherRemittanceReference || p.Currency != original.Currency || p.AmountMinor > original.CashAmountMinor || p.FinalizedAt.Before(original.precisePublisherFinalizedAt) {
		return SplitCreditAdjustmentReceipt{}, ErrEvidence
	}
	bl := adcashevidence.Lookup{Scope: r.scope(), Reference: r.BankMovementReference}
	b, err := reader.ReadBankDebit(evidenceCtx, bl)
	if err != nil {
		return SplitCreditAdjustmentReceipt{}, evidenceError(err)
	}
	if !b.ValidFor(bl) || b.AuthorityID != original.AccountAuthorityID || b.RemittanceAuthorityID != p.AuthorityID || b.RemittanceReference != p.Reference || b.Currency != p.Currency || b.AmountMinor != p.AmountMinor || b.OriginalBankMovementReference == original.AccountConfirmationReference {
		return SplitCreditAdjustmentReceipt{}, ErrEvidence
	}
	var credit *adcashevidence.SplitCredit
	for i := range original.Credits {
		if original.Credits[i].BankMovementReference == b.OriginalBankMovementReference {
			credit = &original.Credits[i]
			break
		}
	}
	if credit == nil || b.AmountMinor > credit.AmountMinor || b.SettledAt.Before(credit.SettledAt) {
		return SplitCreditAdjustmentReceipt{}, ErrEvidence
	}
	pc, bc := p.CanonicalClaims(), b.CanonicalClaims()
	ph, err := adcashevidence.PublisherAdjustmentFingerprint(pc)
	if err != nil || ph != p.EvidenceSHA256 {
		return SplitCreditAdjustmentReceipt{}, ErrEvidence
	}
	bh, err := adcashevidence.BankDebitFingerprint(bc)
	if err != nil || bh != b.EvidenceSHA256 {
		return SplitCreditAdjustmentReceipt{}, ErrEvidence
	}
	praw, err := json.Marshal(pc)
	if err != nil {
		return SplitCreditAdjustmentReceipt{}, ErrEvidence
	}
	braw, err := json.Marshal(bc)
	if err != nil {
		return SplitCreditAdjustmentReceipt{}, ErrEvidence
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return SplitCreditAdjustmentReceipt{}, err
	}
	defer tx.Rollback(ctx)
	if err = guard(ctx, tx); err != nil {
		return SplitCreditAdjustmentReceipt{}, err
	}
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended('advertising-netting-geography-v1',0))`); err != nil {
		return SplitCreditAdjustmentReceipt{}, err
	}
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "franchise:"+r.TenantID+":"+r.CountryCode); err != nil {
		return SplitCreditAdjustmentReceipt{}, err
	}
	if err = guard(ctx, tx); err != nil {
		return SplitCreditAdjustmentReceipt{}, err
	}
	if err = splitCreditDebitReady(ctx, tx); err != nil {
		return SplitCreditAdjustmentReceipt{}, err
	}
	existing, found, err = findSplitCreditAdjustment(ctx, tx, r, fingerprint)
	if err != nil || found {
		return existing, err
	}
	result, _, err := scanSplitCreditAdjustment(tx.QueryRow(ctx, `INSERT INTO configuration.advertising_split_credit_adjustments
 (change_id,tenant_id,country_code,provider,publisher_id,settlement_account_id,requested_by,approved_by,request_sha256,
 remittance_authority_id,remittance_reference,remittance_evidence_sha256,remittance_finalized_at,bank_authority_id,bank_movement_reference,bank_evidence_sha256,bank_settled_at,currency,amount_minor,
 original_change_id,original_transfer_reference,original_bank_movement_reference,publisher_claims,bank_claims)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24)
 RETURNING `+splitCreditDebitColumns, r.ChangeID, r.TenantID, r.CountryCode, r.Provider, r.PublisherID, r.SettlementAccountID, r.RequestedBy, r.ApprovedBy, fingerprint,
		p.AuthorityID, p.Reference, p.EvidenceSHA256, p.FinalizedAt, b.AuthorityID, b.Reference, b.EvidenceSHA256, b.SettledAt, p.Currency, p.AmountMinor, r.OriginalChangeID, credit.TransferReference, credit.BankMovementReference, praw, braw))
	if err != nil {
		return SplitCreditAdjustmentReceipt{}, cashWriteError(err)
	}
	if err = finalize(ctx, tx); err != nil {
		return SplitCreditAdjustmentReceipt{}, err
	}
	if err = guard(ctx, tx); err != nil {
		return SplitCreditAdjustmentReceipt{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return SplitCreditAdjustmentReceipt{}, err
	}
	return result, nil
}
