package fulfillment

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5"
	"time"
)

type payoutJob struct {
	Payout
	destination                                            PayoutDestination
	transferStatus, fundingFingerprint, lease, receiptHash string
	dispatchStarted, leaseUntil                            *time.Time
	nextAttempt                                            time.Time
	providerSequence, verifiedPaid                         int64
}

func (j payoutJob) transfer() PayoutTransfer {
	return PayoutTransfer{PayoutDestination: j.destination, PayoutID: j.ID, AmountMinor: j.Amount.AmountMinor, Currency: j.Amount.Currency}
}
func readPayoutJob(ctx context.Context, tx pgx.Tx, tenant, country, id string, lock bool) (payoutJob, error) {
	var j payoutJob
	header, err := loadPostgresPayout(ctx, tx, tenant, country, id, lock)
	if errors.Is(err, pgx.ErrNoRows) {
		return j, ErrNotFound
	}
	if err != nil {
		return j, err
	}
	j.Payout = header
	suffix := ""
	if lock {
		suffix = " FOR UPDATE"
	}
	err = tx.QueryRow(ctx, `SELECT application_role,bank_reference,verification_id::text,provider_verification_id,destination_reference,expected_holder_name,funding_fingerprint,status,COALESCE(provider_reference,''),COALESCE(settlement_reference,''),provider_sequence,COALESCE(provider_receipt_hash,''),verified_paid_minor,requires_reconciliation,dispatch_started_at,COALESCE(lease_token::text,''),lease_until,next_attempt_at FROM fulfillment.settlement_payout_transfers WHERE tenant_id=$1 AND country=$2 AND payout_id=$3`+suffix, tenant, country, id).Scan(&j.destination.ApplicationRole, &j.destination.BankReference, &j.destination.VerificationID, &j.destination.ProviderVerificationID, &j.destination.DestinationReference, &j.destination.ExpectedHolderName, &j.fundingFingerprint, &j.transferStatus, &j.ProviderReference, &j.SettlementReference, &j.providerSequence, &j.receiptHash, &j.verifiedPaid, &j.RequiresReconciliation, &j.dispatchStarted, &j.lease, &j.leaseUntil, &j.nextAttempt)
	if errors.Is(err, pgx.ErrNoRows) {
		return j, ErrPayoutAuthority
	}
	if err != nil {
		return j, err
	}
	j.destination.TenantID, j.destination.Country, j.destination.AccountID = tenant, country, j.AccountID
	j.ApplicationRole, j.BankReference, j.VerifiedPaidMinor = j.destination.ApplicationRole, j.destination.BankReference, j.verifiedPaid
	j.AccountName = j.destination.ExpectedHolderName
	j.Status = j.transferStatus
	if j.transferStatus == PayoutReserved {
		j.Status = "PENDING_REVIEW"
	}
	if j.verifiedPaid > 0 {
		j.Status = PayoutPaid
	}
	j.CanCancel = j.dispatchStarted == nil && j.verifiedPaid == 0 && (j.transferStatus == PayoutReserved || j.transferStatus == PayoutQueued || j.transferStatus == PayoutReview)
	j.CanRetry = j.transferStatus == PayoutUnknown || j.transferStatus == PayoutReview || j.transferStatus == PayoutFailed || j.transferStatus == PayoutPaid || j.transferStatus == PayoutPending
	return j, nil
}
