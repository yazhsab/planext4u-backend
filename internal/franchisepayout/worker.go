package franchisepayout

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/bankverification"
	"github.com/yazhsab/planext4u-backend/internal/financial"
)

type job struct {
	Payout
	destination      Destination
	dispatchStarted  *time.Time
	lease            string
	providerSequence int64
	receiptHash      string
	verifiedPaid     int64
}

func (j job) transfer() Transfer {
	return Transfer{Destination: j.destination, PayoutID: j.ID, AmountMinor: j.AmountMinor, Currency: j.Currency}
}

const jobSelect = `SELECT id::text,revision,tenant_id::text,country,holder_id::text,bank_reference,verification_id::text,provider_verification_id,destination_reference,expected_holder_name,amount_minor,currency,status,COALESCE(provider_reference,''),COALESCE(settlement_reference,''),attempt_count,created_at,updated_at,dispatch_started_at,COALESCE(lease_token::text,''),provider_sequence,COALESCE(provider_receipt_hash,''),verified_paid_minor,requires_reconciliation FROM fulfillment.franchise_payouts`

func scanJob(row pgx.Row) (job, error) {
	var j job
	err := row.Scan(&j.ID, &j.Revision, &j.destination.TenantID, &j.destination.Country, &j.HolderID, &j.BankReference, &j.destination.VerificationID, &j.destination.ProviderVerificationID, &j.destination.DestinationReference, &j.destination.ExpectedHolderName, &j.AmountMinor, &j.Currency, &j.Status, &j.ProviderReference, &j.SettlementReference, &j.AttemptCount, &j.CreatedAt, &j.UpdatedAt, &j.dispatchStarted, &j.lease, &j.providerSequence, &j.receiptHash, &j.verifiedPaid, &j.RequiresReconciliation)
	j.destination.HolderID = j.HolderID
	j.destination.BankReference = j.BankReference
	if errors.Is(err, pgx.ErrNoRows) {
		return j, ErrConflict
	}
	return j, err
}

func readJob(ctx context.Context, tx pgx.Tx, tenant, country, id string) (job, error) {
	return scanJob(tx.QueryRow(ctx, jobSelect+` WHERE tenant_id=$1 AND country=$2 AND id=$3`, tenant, country, id))
}

func (s *Service) claim(ctx context.Context) (job, bool, error) {
	var j job
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return j, false, err
	}
	defer tx.Rollback(ctx)
	now := s.clock().UTC()
	j, err = scanJob(tx.QueryRow(ctx, jobSelect+` WHERE status IN('QUEUED','DISPATCHING','UNKNOWN','PENDING') AND next_attempt_at<=$1 AND (lease_until IS NULL OR lease_until<=$1) ORDER BY next_attempt_at,id LIMIT 1 FOR UPDATE SKIP LOCKED`, now))
	if errors.Is(err, ErrConflict) {
		return j, false, nil
	}
	if err != nil {
		return j, false, err
	}
	j.lease = uuid.NewString()
	j.AttemptCount++
	j.Revision++
	_, err = tx.Exec(ctx, `UPDATE fulfillment.franchise_payouts SET lease_token=$2,lease_until=$3,attempt_count=attempt_count+1,revision=revision+1,updated_at=$4 WHERE id=$1`, j.ID, j.lease, now.Add(time.Minute), now)
	if err != nil {
		return j, false, err
	}
	if err = tx.Commit(ctx); err != nil {
		return j, false, err
	}
	return j, true, nil
}

// RunOnce is a durable worker step. After an uncertain external result, it asks
// the provider about the same client reference before considering any resubmit.
// The provider protocol must enforce the stable payout ID as its idempotency key.
func (s *Service) RunOnce(ctx context.Context) (bool, error) {
	if s.provider == nil {
		return false, ErrUnavailable
	}
	j, found, err := s.claim(ctx)
	if err != nil || !found {
		return found, err
	}
	initial := j.dispatchStarted == nil
	if initial {
		if err = s.verifyDestination(ctx, j); err != nil {
			_ = s.hold(ctx, j, Review, false)
			return true, err
		}
		var proceed bool
		j, proceed, err = s.prepare(ctx, j)
		if err != nil || !proceed {
			return true, err
		}
	}
	receipt, err := s.provider.Status(ctx, j.transfer())
	if err != nil {
		_ = s.hold(ctx, j, Unknown, false)
		return true, ErrUnavailable
	}
	if err = validateReceipt(j.transfer(), receipt); err != nil {
		_ = s.anomaly(ctx, j, receipt, "RECEIPT_CORRELATION")
		return true, err
	}
	if receipt.Status == "NOT_FOUND" {
		if j.ProviderReference != "" || j.verifiedPaid != 0 {
			_ = s.anomaly(ctx, j, receipt, "ACCEPTED_TRANSFER_MISSING")
			return true, ErrUnverified
		}
		if !initial {
			if err = s.verifyDestination(ctx, j); err != nil {
				_ = s.hold(ctx, j, Unknown, false)
				return true, err
			}
			var proceed bool
			j, proceed, err = s.prepare(ctx, j)
			if err != nil || !proceed {
				return true, err
			}
		}
		receipt, err = s.provider.Submit(ctx, j.transfer())
		if err != nil {
			_ = s.hold(ctx, j, Unknown, false)
			return true, ErrUnavailable
		}
		if err = validateReceipt(j.transfer(), receipt); err != nil || receipt.Status == "NOT_FOUND" {
			_ = s.anomaly(ctx, j, receipt, "SUBMISSION_CORRELATION")
			return true, ErrUnverified
		}
	}
	return true, s.acceptReceipt(ctx, j, receipt)
}

func (s *Service) verifyDestination(ctx context.Context, j job) error {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return err
	}
	d, err := readDestination(ctx, tx, j.destination.TenantID, j.destination.Country, j.HolderID, j.BankReference, s.clock().UTC())
	_ = tx.Rollback(ctx)
	if err != nil {
		return err
	}
	if d != j.destination {
		return ErrUnverified
	}
	proof, err := s.provider.VerifyDestination(ctx, d)
	if err != nil {
		return ErrUnavailable
	}
	if proof.Destination != d || !proof.Verified || !proof.NameMatched || bankverification.NormalizeName(proof.HolderName) != bankverification.NormalizeName(d.ExpectedHolderName) {
		return ErrUnverified
	}
	return nil
}

// The same advisory lock as profit close/reversal protects this last accounting
// check and the durable dispatch marker. Changes after this marker create debt
// or reconciliation; an already possible bank transfer is never silently freed.
func (s *Service) prepare(ctx context.Context, claimed job) (job, bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return claimed, false, err
	}
	defer tx.Rollback(ctx)
	if err = lock(ctx, tx, claimed.destination.TenantID, claimed.destination.Country); err != nil {
		return claimed, false, err
	}
	j, err := readJob(ctx, tx, claimed.destination.TenantID, claimed.destination.Country, claimed.ID)
	if err != nil {
		return j, false, err
	}
	if j.lease != claimed.lease || j.Status == Cancelled || j.Status == Paid || j.Status == Failed || j.Status == Review {
		return j, false, nil
	}
	d, err := readDestination(ctx, tx, j.destination.TenantID, j.destination.Country, j.HolderID, j.BankReference, s.clock().UTC())
	if err == nil && d != j.destination {
		err = ErrUnverified
	}
	if err == nil {
		var account Account
		account, err = accountFor(ctx, tx, j.destination.TenantID, j.destination.Country, j.HolderID, j.Currency, s.clock().UTC(), nil)
		if err == nil && account.RequiresReconciliation {
			err = ErrInsufficient
		}
	}
	if err != nil {
		if !errors.Is(err, ErrUnverified) && !errors.Is(err, ErrInsufficient) {
			return j, false, err
		}
		state := Review
		if j.dispatchStarted != nil {
			state = Unknown
		}
		_, e := tx.Exec(ctx, `UPDATE fulfillment.franchise_payouts SET status=$2,revision=revision+1,lease_token=NULL,lease_until=NULL,next_attempt_at=$3,updated_at=$4 WHERE id=$1`, j.ID, state, s.clock().UTC().Add(time.Minute), s.clock().UTC())
		if e != nil {
			return j, false, e
		}
		return j, false, tx.Commit(ctx)
	}
	now := s.clock().UTC()
	_, err = tx.Exec(ctx, `UPDATE fulfillment.franchise_payouts SET status='DISPATCHING',dispatch_started_at=COALESCE(dispatch_started_at,$2),revision=revision+1,updated_at=$2 WHERE id=$1`, j.ID, now)
	if err != nil {
		return j, false, err
	}
	if err = tx.Commit(ctx); err != nil {
		return j, false, err
	}
	j.Status = Dispatching
	if j.dispatchStarted == nil {
		j.dispatchStarted = &now
	}
	j.Revision++
	return j, true, nil
}

func validateReceipt(transfer Transfer, r Receipt) error {
	if !validTransfer(transfer) || r.Transfer != transfer {
		return ErrUnverified
	}
	if r.Status == "NOT_FOUND" {
		if r.Sequence != 0 || r.ProviderReference != "" || r.ReceiptID != "" || r.SettlementReference != "" {
			return ErrUnverified
		}
		return nil
	}
	if r.Status != "PENDING" && r.Status != "SUCCEEDED" && r.Status != "FAILED" || r.Sequence < 1 || !opaque(r.ProviderReference) || !opaque(r.ReceiptID) || len(r.ReceiptID) < 8 {
		return ErrUnverified
	}
	if r.Status == "SUCCEEDED" && (!opaque(r.SettlementReference) || len(r.SettlementReference) < 8) {
		return ErrUnverified
	}
	if r.Status != "SUCCEEDED" && r.SettlementReference != "" {
		return ErrUnverified
	}
	return nil
}

func validDestination(d Destination) bool {
	return validScope(d.TenantID, d.Country) && validID(d.HolderID) && bankReference(d.BankReference) && validID(d.VerificationID) && opaque(d.ProviderVerificationID) && opaque(d.DestinationReference) && len(bankverification.NormalizeName(d.ExpectedHolderName)) >= 2 && utf8.RuneCountInString(d.ExpectedHolderName) <= 120
}
func validTransfer(t Transfer) bool {
	return validDestination(t.Destination) && validID(t.PayoutID) && t.AmountMinor > 0 && t.AmountMinor <= financial.MaxSafeMinor && len(t.Currency) == 3 && t.Currency[0] >= 'A' && t.Currency[0] <= 'Z' && t.Currency[1] >= 'A' && t.Currency[1] <= 'Z' && t.Currency[2] >= 'A' && t.Currency[2] <= 'Z'
}

func (s *Service) hold(ctx context.Context, j job, status string, anomaly bool) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = lock(ctx, tx, j.destination.TenantID, j.destination.Country); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE fulfillment.franchise_payouts SET status=$4,requires_reconciliation=requires_reconciliation OR $5,revision=revision+1,lease_token=NULL,lease_until=NULL,next_attempt_at=$6,updated_at=$7
 WHERE tenant_id=$1 AND country=$2 AND id=$3 AND lease_token=$8 AND status NOT IN('PAID','FAILED','CANCELLED')`, j.destination.TenantID, j.destination.Country, j.ID, status, anomaly, s.clock().UTC().Add(time.Minute), s.clock().UTC(), j.lease)
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Service) anomaly(ctx context.Context, j job, r Receipt, reason string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = lock(ctx, tx, j.destination.TenantID, j.destination.Country); err != nil {
		return err
	}
	if err = recordAnomaly(ctx, tx, j.ID, digest(r), reason, s.clock().UTC()); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func recordAnomaly(ctx context.Context, tx pgx.Tx, id, hash, reason string, now time.Time) error {
	_, err := tx.Exec(ctx, `INSERT INTO fulfillment.franchise_payout_anomalies(id,payout_id,receipt_hash,reason,created_at) VALUES($1,$2,$3,$4,$5) ON CONFLICT(payout_id,receipt_hash) DO NOTHING`, uuid.NewString(), id, hash, reason, now)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE fulfillment.franchise_payouts SET requires_reconciliation=true,status=CASE WHEN verified_paid_minor>0 THEN 'PAID' ELSE 'REQUIRES_REVIEW' END,revision=revision+1,lease_token=NULL,lease_until=NULL,updated_at=$2 WHERE id=$1 AND dispatch_started_at IS NOT NULL`, id, now)
	return err
}

func (s *Service) acceptReceipt(ctx context.Context, claimed job, r Receipt) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = lock(ctx, tx, claimed.destination.TenantID, claimed.destination.Country); err != nil {
		return err
	}
	// Claiming takes only the row lock. Hold it through the recheck
	// decision so another worker cannot replace the observed lease.
	j, err := scanJob(tx.QueryRow(ctx, jobSelect+` WHERE tenant_id=$1 AND country=$2 AND id=$3 FOR UPDATE`,
		claimed.destination.TenantID, claimed.destination.Country, claimed.ID))
	if err != nil {
		return err
	}
	if j.dispatchStarted == nil || j.Status == Cancelled {
		return ErrUnverified
	}
	hash := digest(r)
	reject := func(reason string) error {
		if e := recordAnomaly(ctx, tx, j.ID, hash, reason, s.clock().UTC()); e != nil {
			return e
		}
		if e := tx.Commit(ctx); e != nil {
			return e
		}
		return ErrUnverified
	}
	if j.ProviderReference != "" && j.ProviderReference != r.ProviderReference {
		return reject("PROVIDER_REFERENCE_CHANGED")
	}
	if j.SettlementReference != "" && r.Status == "SUCCEEDED" && j.SettlementReference != r.SettlementReference {
		return reject("SETTLEMENT_REFERENCE_CHANGED")
	}
	if r.Sequence < j.providerSequence {
		return s.releaseLease(ctx, tx, j, claimed.lease)
	}
	resolvePaidReview := j.RequiresReconciliation && j.verifiedPaid > 0 && j.Status == Unknown &&
		j.lease == claimed.lease && r.Status == "SUCCEEDED"
	if r.Sequence == j.providerSequence {
		if hash != j.receiptHash {
			return reject("SEQUENCE_CHANGED")
		}
		if j.verifiedPaid > 0 && r.Status != "SUCCEEDED" {
			if j.lease != claimed.lease {
				return ErrUnverified
			}
			return reject("TERMINAL_CHANGED")
		}
		// An explicitly approved recheck may restore the already verified state.
		if j.Status == Unknown || j.Status == Dispatching {
			_, err = tx.Exec(ctx, `UPDATE fulfillment.franchise_payouts SET status=$2,requires_reconciliation=requires_reconciliation AND NOT $3,revision=revision+1 WHERE id=$1`, j.ID, receiptState(r.Status), resolvePaidReview)
			if err != nil {
				return err
			}
		}
		return s.releaseLease(ctx, tx, j, claimed.lease)
	}
	state := receiptState(r.Status)
	// Provider references and receipt IDs are global bridge identifiers. Lock
	// them in a stable order before checking ownership across tenant scopes.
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
	var registry bool
	if err = tx.QueryRow(ctx, `SELECT to_regclass('fulfillment.payout_provider_reference_registry') IS NOT NULL`).Scan(&registry); err != nil {
		return err
	}
	if registry {
		err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM fulfillment.payout_provider_reference_registry WHERE((kind='TRANSFER' AND reference=$1) OR(kind='RECEIPT' AND reference=$2) OR(kind='SETTLEMENT' AND reference=$4 AND $4<>'')) AND(domain<>'FRANCHISE' OR payout_id<>$3))`, r.ProviderReference, r.ReceiptID, j.ID, r.SettlementReference).Scan(&reused)
	} else {
		err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM fulfillment.franchise_payout_receipts WHERE receipt_id=$1 AND payout_id<>$3)
 OR EXISTS(SELECT 1 FROM fulfillment.franchise_payouts WHERE provider_reference=$2 AND id<>$3) OR EXISTS(SELECT 1 FROM fulfillment.franchise_payouts WHERE settlement_reference=$4 AND $4<>'' AND id<>$3)`, r.ReceiptID, r.ProviderReference, j.ID, r.SettlementReference).Scan(&reused)
	}
	if err != nil {
		return err
	}
	if reused {
		return reject("REFERENCE_REUSED")
	}
	var previousStatus string
	if j.providerSequence > 0 {
		if err = tx.QueryRow(ctx, `SELECT status FROM fulfillment.franchise_payout_receipts WHERE payout_id=$1 AND sequence=$2`, j.ID, j.providerSequence).Scan(&previousStatus); err != nil {
			return err
		}
	}
	conflict := j.verifiedPaid > 0 && r.Status != "SUCCEEDED" ||
		j.verifiedPaid == 0 && previousStatus == "FAILED" && r.Status != "FAILED"
	if conflict {
		if err = recordAnomaly(ctx, tx, j.ID, hash, "TERMINAL_CHANGED", s.clock().UTC()); err != nil {
			return err
		}
	}
	if j.verifiedPaid > 0 {
		state = Paid
	}
	paid := j.verifiedPaid
	if r.Status == "SUCCEEDED" {
		paid = j.AmountMinor
	}
	receiptJSON, _ := json.Marshal(r)
	_, err = tx.Exec(ctx, `INSERT INTO fulfillment.franchise_payout_receipts(payout_id,sequence,receipt_id,receipt_hash,receipt,status,received_at) VALUES($1,$2,$3,$4,$5,$6,$7)`, j.ID, r.Sequence, r.ReceiptID, hash, receiptJSON, r.Status, s.clock().UTC())
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE fulfillment.franchise_payouts SET status=$2,provider_reference=$3,settlement_reference=COALESCE(NULLIF($4,''),settlement_reference),provider_sequence=$5,provider_receipt_hash=$6,verified_paid_minor=$7,
 requires_reconciliation=(requires_reconciliation AND NOT $11) OR $8,revision=revision+1,lease_token=NULL,lease_until=NULL,next_attempt_at=$9,updated_at=$10 WHERE id=$1`, j.ID, state, r.ProviderReference, r.SettlementReference, r.Sequence, hash, paid, conflict, s.clock().UTC().Add(time.Minute), s.clock().UTC(), resolvePaidReview)
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Service) releaseLease(ctx context.Context, tx pgx.Tx, j job, lease string) error {
	_, err := tx.Exec(ctx, `UPDATE fulfillment.franchise_payouts SET lease_token=NULL,lease_until=NULL,next_attempt_at=$3,updated_at=$4 WHERE id=$1 AND lease_token=$2`, j.ID, lease, s.clock().UTC().Add(time.Minute), s.clock().UTC())
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func receiptState(status string) string {
	switch status {
	case "SUCCEEDED":
		return Paid
	case "FAILED":
		return Failed
	default:
		return Pending
	}
}
