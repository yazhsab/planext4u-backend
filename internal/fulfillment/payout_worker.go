package fulfillment

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/bankverification"
	"github.com/yazhsab/planext4u-backend/internal/settlementsource"
	"sort"
	"time"
)

func (s *PostgresService) claimPayout(ctx context.Context) (payoutJob, bool, error) {
	var empty payoutJob
	var id, tenant, country, account string
	now := s.Now()
	err := s.pool.QueryRow(ctx, `SELECT payout_id::text,tenant_id::text,country,account_identity_id::text FROM fulfillment.settlement_payout_transfers WHERE status IN('QUEUED','DISPATCHING','UNKNOWN','PENDING') AND next_attempt_at<=$1 AND(lease_until IS NULL OR lease_until<=$1) ORDER BY next_attempt_at,payout_id LIMIT 1`, now).Scan(&id, &tenant, &country, &account)
	if errors.Is(err, pgx.ErrNoRows) {
		return empty, false, nil
	}
	if err != nil {
		return empty, false, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return empty, false, err
	}
	defer tx.Rollback(ctx)
	if err = payoutLock(ctx, tx, tenant, country, account); err != nil {
		return empty, false, err
	}
	j, err := readPayoutJob(ctx, tx, tenant, country, id, true)
	if err != nil {
		return j, false, err
	}
	if j.nextAttempt.After(now) || j.leaseUntil != nil && j.leaseUntil.After(now) || j.transferStatus != PayoutQueued && j.transferStatus != PayoutDispatching && j.transferStatus != PayoutUnknown && j.transferStatus != PayoutPending {
		return j, false, nil
	}
	j.lease = uuid.NewString()
	j.AttemptCount++
	j.Revision++
	if _, err = tx.Exec(ctx, `UPDATE fulfillment.settlement_payout_transfers SET lease_token=$2,lease_until=$3,updated_at=$4 WHERE payout_id=$1`, id, j.lease, now.Add(time.Minute), now); err != nil {
		return j, false, err
	}
	if _, err = tx.Exec(ctx, `UPDATE fulfillment.payouts SET attempt_count=attempt_count+1,revision=revision+1,updated_at=$2 WHERE id=$1`, id, now); err != nil {
		return j, false, err
	}
	return j, true, tx.Commit(ctx)
}

// RunPayoutOnce never trusts an operator outcome. Durable dispatch is recorded
// before a provider effect, and every uncertain attempt recovers by exact-ID
// authenticated lookup before any possible same-key submission.
func (s *PostgresService) RunPayoutOnce(ctx context.Context) (bool, error) {
	_, provider, validator := s.payoutConfiguration.current()
	if provider == nil || validator == nil {
		return false, ErrPayoutUnavailable
	}
	j, found, err := s.claimPayout(ctx)
	if err != nil || !found {
		return found, err
	}
	initial := j.dispatchStarted == nil
	if initial {
		if err = s.verifyPayoutDestination(ctx, provider, j); err != nil {
			state := PayoutReview
			reconcile := true
			if errors.Is(err, ErrPayoutUnavailable) {
				state = PayoutQueued
				reconcile = false
			}
			_ = s.holdPayout(ctx, j, state, reconcile)
			return true, err
		}
		var proceed bool
		j, proceed, err = s.preparePayout(ctx, j)
		if err != nil || !proceed {
			return true, err
		}
	}
	receipt, err := provider.Status(ctx, j.transfer())
	if err != nil {
		if errors.Is(err, ErrPayoutAuthority) {
			_ = s.payoutAnomaly(ctx, j, receipt, "RECEIPT_CORRELATION")
			return true, err
		}
		_ = s.holdPayout(ctx, j, PayoutUnknown, false)
		return true, ErrPayoutUnavailable
	}
	if err = validatePayoutReceipt(j.transfer(), receipt); err != nil {
		_ = s.payoutAnomaly(ctx, j, receipt, "RECEIPT_CORRELATION")
		return true, err
	}
	if receipt.Status == "NOT_FOUND" {
		if j.ProviderReference != "" || j.verifiedPaid > 0 {
			_ = s.payoutAnomaly(ctx, j, receipt, "ACCEPTED_TRANSFER_MISSING")
			return true, ErrPayoutAuthority
		}
		if !initial {
			if err = s.verifyPayoutDestination(ctx, provider, j); err != nil {
				_ = s.holdPayout(ctx, j, PayoutUnknown, false)
				return true, err
			}
			var proceed bool
			j, proceed, err = s.preparePayout(ctx, j)
			if err != nil || !proceed {
				return true, err
			}
		}
		receipt, err = s.submitWithPayoutAuthority(ctx, provider, j)
		if err != nil {
			if errors.Is(err, ErrPayoutAuthority) {
				_ = s.payoutAnomaly(ctx, j, receipt, "SUBMISSION_CORRELATION")
				return true, err
			}
			_ = s.holdPayout(ctx, j, PayoutUnknown, false)
			return true, ErrPayoutUnavailable
		}
		if err = validatePayoutReceipt(j.transfer(), receipt); err != nil || receipt.Status == "NOT_FOUND" {
			_ = s.payoutAnomaly(ctx, j, receipt, "SUBMISSION_CORRELATION")
			return true, ErrPayoutAuthority
		}
	}
	return true, s.acceptPayoutReceipt(ctx, j, receipt)
}

// Retain the shared lifecycle and purchased-source authority locks across the
// bounded external submission. A concurrent rejection/refund either precedes
// this final check or waits until the bank attempt has a durable recovery key.
// Do not retain the payout row/account lock here: another worker recovering an
// expired lease must still be able to poll the already accepted transfer.
func (s *PostgresService) submitWithPayoutAuthority(ctx context.Context, provider PayoutProvider, j payoutJob) (PayoutReceipt, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return PayoutReceipt{}, err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1,0))`, "commercialgeo:"+j.tenantID); err != nil {
		return PayoutReceipt{}, err
	}
	destination, err := s.readPayoutDestination(ctx, tx, j.tenantID, j.country, j.AccountID, j.destination.ApplicationRole)
	if err != nil {
		return PayoutReceipt{}, err
	}
	if destination != j.destination {
		return PayoutReceipt{}, ErrPayoutAuthority
	}
	funding, err := s.validatePayoutFunding(ctx, tx, j.Payout, j.destination.ApplicationRole)
	if err != nil {
		return PayoutReceipt{}, err
	}
	if funding.Fingerprint != j.fundingFingerprint {
		return PayoutReceipt{}, ErrPayoutAuthority
	}
	return provider.Submit(ctx, j.transfer())
}
func (s *PostgresService) verifyPayoutDestination(ctx context.Context, provider PayoutProvider, j payoutJob) error {
	d, err := s.readPayoutDestination(ctx, s.pool, j.tenantID, j.country, j.AccountID, j.destination.ApplicationRole)
	if err != nil {
		return err
	}
	if d != j.destination {
		return ErrPayoutAuthority
	}
	proof, err := provider.VerifyDestination(ctx, d)
	if err != nil {
		return err
	}
	if proof.PayoutDestination != d || !proof.Verified || !proof.NameMatched || bankverification.NormalizeName(proof.HolderName) != bankverification.NormalizeName(d.ExpectedHolderName) {
		return ErrPayoutAuthority
	}
	return nil
}
func (s *PostgresService) preparePayout(ctx context.Context, claimed payoutJob) (payoutJob, bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return claimed, false, err
	}
	defer tx.Rollback(ctx)
	if err = payoutLock(ctx, tx, claimed.tenantID, claimed.country, claimed.AccountID); err != nil {
		return claimed, false, err
	}
	j, err := readPayoutJob(ctx, tx, claimed.tenantID, claimed.country, claimed.ID, true)
	if err != nil {
		return j, false, err
	}
	if j.lease != claimed.lease || j.transferStatus == PayoutCancelled || j.transferStatus == PayoutPaid || j.transferStatus == PayoutFailed || j.transferStatus == PayoutReview {
		return j, false, nil
	}
	d, err := s.readPayoutDestination(ctx, tx, j.tenantID, j.country, j.AccountID, j.destination.ApplicationRole)
	if err == nil && d != j.destination {
		err = ErrPayoutAuthority
	}
	if err == nil {
		var funding settlementsource.Snapshot
		funding, err = s.validatePayoutFunding(ctx, tx, j.Payout, j.destination.ApplicationRole)
		if err == nil && funding.Fingerprint != j.fundingFingerprint {
			err = ErrPayoutAuthority
		}
	}
	if err == nil {
		err = s.checkPayoutAccount(ctx, tx, j.Payout, j.destination.ApplicationRole, j.ID)
	}
	if err != nil {
		state := PayoutQueued
		if j.dispatchStarted != nil {
			state = PayoutUnknown
		}
		review := errors.Is(err, ErrPayoutAuthority) || errors.Is(err, settlementsource.ErrIneligible)
		if review && j.dispatchStarted == nil {
			state = PayoutReview
		}
		if e := s.updatePayoutHold(ctx, tx, j, state, review); e != nil {
			return j, false, e
		}
		if e := tx.Commit(ctx); e != nil {
			return j, false, e
		}
		return j, false, err
	}
	now := s.Now()
	if _, err = tx.Exec(ctx, `UPDATE fulfillment.settlement_payout_transfers SET status='DISPATCHING',dispatch_started_at=COALESCE(dispatch_started_at,$2),updated_at=$2 WHERE payout_id=$1`, j.ID, now); err != nil {
		return j, false, err
	}
	if _, err = tx.Exec(ctx, `UPDATE fulfillment.payouts SET status='DISPATCHING',revision=revision+1,updated_at=$2 WHERE id=$1`, j.ID, now); err != nil {
		return j, false, err
	}
	if err = tx.Commit(ctx); err != nil {
		return j, false, err
	}
	j.transferStatus = PayoutDispatching
	j.Revision++
	if j.dispatchStarted == nil {
		j.dispatchStarted = &now
	}
	return j, true, nil
}
func (s *PostgresService) updatePayoutHold(ctx context.Context, tx pgx.Tx, j payoutJob, state string, review bool) error {
	result, err := tx.Exec(ctx, `UPDATE fulfillment.settlement_payout_transfers SET status=$2,requires_reconciliation=requires_reconciliation OR $3,lease_token=NULL,lease_until=NULL,next_attempt_at=$4,updated_at=$5 WHERE payout_id=$1 AND lease_token=$6 AND status NOT IN('PAID','FAILED','CANCELLED')`, j.ID, state, review, s.Now().Add(time.Minute), s.Now(), j.lease)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		return nil
	}
	_, err = tx.Exec(ctx, `UPDATE fulfillment.payouts SET status=$2,revision=revision+1,updated_at=$3 WHERE id=$1`, j.ID, state, s.Now())
	return err
}
func (s *PostgresService) holdPayout(ctx context.Context, j payoutJob, state string, review bool) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = payoutLock(ctx, tx, j.tenantID, j.country, j.AccountID); err != nil {
		return err
	}
	if err = s.updatePayoutHold(ctx, tx, j, state, review); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
func (s *PostgresService) payoutAnomaly(ctx context.Context, j payoutJob, r PayoutReceipt, reason string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = payoutLock(ctx, tx, j.tenantID, j.country, j.AccountID); err != nil {
		return err
	}
	if err = s.recordPayoutAnomaly(ctx, tx, j.ID, digest(r), reason); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
func (s *PostgresService) recordPayoutAnomaly(ctx context.Context, tx pgx.Tx, id, hash, reason string) error {
	if _, err := tx.Exec(ctx, `INSERT INTO fulfillment.settlement_payout_anomalies(id,payout_id,receipt_hash,reason,created_at) VALUES($1,$2,$3,$4,$5) ON CONFLICT(payout_id,receipt_hash) DO NOTHING`, uuid.NewString(), id, hash, reason, s.Now()); err != nil {
		return err
	}
	var state string
	err := tx.QueryRow(ctx, `UPDATE fulfillment.settlement_payout_transfers SET requires_reconciliation=true,status=CASE WHEN verified_paid_minor>0 THEN 'PAID' ELSE 'REQUIRES_REVIEW' END,lease_token=NULL,lease_until=NULL,updated_at=$2 WHERE payout_id=$1 AND dispatch_started_at IS NOT NULL RETURNING status`, id, s.Now()).Scan(&state)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE fulfillment.payouts SET status=$2,revision=revision+1,updated_at=$3 WHERE id=$1`, id, state, s.Now())
	return err
}

func (s *PostgresService) acceptPayoutReceipt(ctx context.Context, claimed payoutJob, r PayoutReceipt) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = payoutLock(ctx, tx, claimed.tenantID, claimed.country, claimed.AccountID); err != nil {
		return err
	}
	j, err := readPayoutJob(ctx, tx, claimed.tenantID, claimed.country, claimed.ID, true)
	if err != nil {
		return err
	}
	if j.dispatchStarted == nil || j.transferStatus == PayoutCancelled {
		return ErrPayoutAuthority
	}
	hash := digest(r)
	reject := func(reason string) error {
		if e := s.recordPayoutAnomaly(ctx, tx, j.ID, hash, reason); e != nil {
			return e
		}
		if e := tx.Commit(ctx); e != nil {
			return e
		}
		return ErrPayoutAuthority
	}
	if j.ProviderReference != "" && j.ProviderReference != r.ProviderReference {
		return reject("PROVIDER_REFERENCE_CHANGED")
	}
	if j.SettlementReference != "" && r.Status == "SUCCEEDED" && j.SettlementReference != r.SettlementReference {
		return reject("SETTLEMENT_REFERENCE_CHANGED")
	}
	if r.Sequence < j.providerSequence {
		return s.releasePayoutLease(ctx, tx, j, claimed.lease)
	}
	if r.Sequence == j.providerSequence {
		if hash != j.receiptHash {
			return reject("SEQUENCE_CHANGED")
		}
		if j.transferStatus == PayoutUnknown || j.transferStatus == PayoutDispatching {
			state := payoutReceiptState(r.Status)
			if j.verifiedPaid > 0 {
				state = PayoutPaid
			}
			if _, err = tx.Exec(ctx, `UPDATE fulfillment.settlement_payout_transfers SET status=$2 WHERE payout_id=$1`, j.ID, state); err != nil {
				return err
			}
			if _, err = tx.Exec(ctx, `UPDATE fulfillment.payouts SET status=$2,revision=revision+1 WHERE id=$1`, j.ID, state); err != nil {
				return err
			}
		}
		return s.releasePayoutLease(ctx, tx, j, claimed.lease)
	}
	keys := []string{"franchise-provider-reference:" + r.ProviderReference, "franchise-receipt:" + r.ReceiptID}
	if r.SettlementReference != "" {
		keys = append(keys, "franchise-settlement-reference:"+r.SettlementReference)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, key); err != nil {
			return err
		}
	}
	var reused bool
	if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM fulfillment.payout_provider_reference_registry WHERE((kind='TRANSFER' AND reference=$1) OR(kind='RECEIPT' AND reference=$2) OR(kind='SETTLEMENT' AND reference=$4 AND $4<>'')) AND(domain<>'SETTLEMENT' OR payout_id<>$3))`, r.ProviderReference, r.ReceiptID, j.ID, r.SettlementReference).Scan(&reused); err != nil {
		return err
	}
	if reused {
		return reject("REFERENCE_REUSED")
	}
	previousStatus := ""
	if j.providerSequence > 0 {
		if err = tx.QueryRow(ctx, `SELECT status FROM fulfillment.settlement_payout_receipts WHERE payout_id=$1 AND sequence=$2`, j.ID, j.providerSequence).Scan(&previousStatus); err != nil {
			return err
		}
	}
	conflict := j.verifiedPaid > 0 && r.Status != "SUCCEEDED" || previousStatus == "FAILED" && r.Status != "FAILED"
	if conflict {
		if err = s.recordPayoutAnomaly(ctx, tx, j.ID, hash, "TERMINAL_CHANGED"); err != nil {
			return err
		}
	}
	state, paid := payoutReceiptState(r.Status), j.verifiedPaid
	if r.Status == "SUCCEEDED" {
		paid = j.Amount.AmountMinor
	}
	if paid > 0 {
		state = PayoutPaid
	}
	body, _ := json.Marshal(r)
	if _, err = tx.Exec(ctx, `INSERT INTO fulfillment.settlement_payout_receipts(payout_id,sequence,receipt_id,receipt_hash,receipt,status,received_at) VALUES($1,$2,$3,$4,$5,$6,$7)`, j.ID, r.Sequence, r.ReceiptID, hash, body, r.Status, s.Now()); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `UPDATE fulfillment.settlement_payout_transfers SET status=$2,provider_reference=$3,settlement_reference=COALESCE(NULLIF($4,''),settlement_reference),provider_sequence=$5,provider_receipt_hash=$6,verified_paid_minor=$7,requires_reconciliation=requires_reconciliation OR $8,lease_token=NULL,lease_until=NULL,next_attempt_at=$9,updated_at=$10 WHERE payout_id=$1`, j.ID, state, r.ProviderReference, r.SettlementReference, r.Sequence, hash, paid, conflict, s.Now().Add(time.Minute), s.Now()); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `UPDATE fulfillment.payouts SET status=$2,provider_reference=$3,revision=revision+1,updated_at=$4 WHERE id=$1`, j.ID, state, r.ProviderReference, s.Now()); err != nil {
		return err
	}
	// Only an authenticated final failure with no previously verified cash may
	// release source claims. Unknown/pending/contradictory receipts never do.
	if r.Status == "FAILED" && paid == 0 && !conflict {
		if _, err = tx.Exec(ctx, `DELETE FROM fulfillment.payout_entry_claims WHERE payout_id=$1`, j.ID); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}
func (s *PostgresService) releasePayoutLease(ctx context.Context, tx pgx.Tx, j payoutJob, lease string) error {
	_, err := tx.Exec(ctx, `UPDATE fulfillment.settlement_payout_transfers SET lease_token=NULL,lease_until=NULL,next_attempt_at=$3,updated_at=$4 WHERE payout_id=$1 AND lease_token=$2`, j.ID, lease, s.Now().Add(time.Minute), s.Now())
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}
func payoutReceiptState(status string) string {
	switch status {
	case "SUCCEEDED":
		return PayoutPaid
	case "FAILED":
		return PayoutFailed
	default:
		return PayoutPending
	}
}
