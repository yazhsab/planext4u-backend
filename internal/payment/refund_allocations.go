package payment

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// RefundAllocation owns one bounded refund obligation. At most one unresolved
// allocation per payment is submitted, allowing unambiguous signed callbacks
// even when the provider's HTTP response was lost. A retry never repeats a POST.
type RefundAllocation struct {
	ID                      string    `json:"id"`
	PaymentID               string    `json:"payment_id"`
	AllocationID            string    `json:"allocation_id"`
	Amount                  Money     `json:"amount"`
	Status                  Status    `json:"status"`
	ProviderRefundReference string    `json:"provider_refund_reference,omitempty"`
	CreatedAt               time.Time `json:"created_at"`
	UpdatedAt               time.Time `json:"updated_at"`
	fingerprint             string
}
type AllocationRefunder interface {
	RefundAllocationOnce(context.Context, Scope, string, string, Money, string) (RefundAllocation, error)
}

func (service *PostgresService) GetRefundAllocation(ctx context.Context, scope Scope, paymentID, allocationID string) (RefundAllocation, error) {
	if ctx == nil || !postgresPaymentScope(scope) || !paymentUUID(paymentID) || !safeID(allocationID) {
		return RefundAllocation{}, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, paymentOperationTimeout)
	defer cancel()
	value, err := scanRefundAllocation(service.pool.QueryRow(ctx, refundAllocationSelect+` WHERE payment_id=$1 AND allocation_id=$2 AND tenant_id=$3 AND country=$4 AND customer_identity_id=$5 AND EXISTS(SELECT 1 FROM payment.payments p WHERE p.id=$1 AND p.tenant_id=$3 AND p.country=$4 AND p.customer_identity_id=$5)`, paymentID, allocationID, scope.TenantID, scope.Country, scope.CustomerID))
	if errors.Is(err, pgx.ErrNoRows) {
		return RefundAllocation{}, ErrPaymentNotFound
	}
	return value, err
}

const refundAllocationSelect = `SELECT id::text,payment_id::text,allocation_id,amount_minor,currency,status,coalesce(provider_refund_reference,''),created_at,updated_at,request_fingerprint FROM payment.refund_allocations`

func scanRefundAllocation(row pgx.Row) (RefundAllocation, error) {
	var v RefundAllocation
	err := row.Scan(&v.ID, &v.PaymentID, &v.AllocationID, &v.Amount.AmountMinor, &v.Amount.Currency, &v.Status, &v.ProviderRefundReference, &v.CreatedAt, &v.UpdatedAt, &v.fingerprint)
	return v, err
}
func (service *PostgresService) RefundAllocationOnce(ctx context.Context, scope Scope, paymentID, allocationID string, amount Money, reason string) (RefundAllocation, error) {
	if ctx == nil || !postgresPaymentScope(scope) || !paymentUUID(paymentID) || !safeID(allocationID) || len(allocationID) > 128 || amount.AmountMinor < 1 || !validMoney(amount) || len(strings.TrimSpace(reason)) < 3 || len(reason) > 500 {
		return RefundAllocation{}, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, paymentOperationTimeout)
	defer cancel()
	tx, err := service.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return RefundAllocation{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	fingerprint := paymentFingerprint(fmt.Sprintf("allocation-refund\x00%s\x00%s\x00%d\x00%s\x00%s", paymentID, allocationID, amount.AmountMinor, amount.Currency, reason))
	value, found, err := loadPostgresPayment(ctx, tx, scope, paymentID, true)
	if err != nil {
		return RefundAllocation{}, err
	}
	if !found {
		return RefundAllocation{}, ErrPaymentNotFound
	}
	// Wallet compensation uses the single stable legacy refund command;
	// allocating it through multiple generic commands would bypass its cap.
	if strings.HasPrefix(value.OrderReference, "cash-topup-") {
		return RefundAllocation{}, ErrInvalidTransition
	}
	prior, err := scanRefundAllocation(tx.QueryRow(ctx, refundAllocationSelect+` WHERE payment_id=$1 AND allocation_id=$2`, paymentID, allocationID))
	if err == nil {
		if prior.Amount != amount || prior.fingerprint != fingerprint {
			return RefundAllocation{}, ErrIdempotencyConflict
		}
		return prior, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return RefundAllocation{}, err
	}
	if value.RefundAmount != nil || (value.Status != StatusCaptured && value.Status != StatusReconciled && !(value.Method == MethodCOD && value.Status == StatusAuthorisationPending)) || amount.Currency != value.Amount.Currency {
		return RefundAllocation{}, ErrInvalidTransition
	}
	var reserved int64
	var pending bool
	if err := tx.QueryRow(ctx, `SELECT COALESCE(sum(amount_minor),0),COALESCE(bool_or(status<>'REFUNDED'),false) FROM payment.refund_allocations WHERE payment_id=$1`, paymentID).Scan(&reserved, &pending); err != nil {
		return RefundAllocation{}, err
	}
	capacity, capacityErr := refundablePaymentCapacity(value)
	if capacityErr != nil {
		return RefundAllocation{}, capacityErr
	}
	if reserved > capacity || amount.AmountMinor > capacity-reserved {
		return RefundAllocation{}, ErrInvalidRequest
	}
	if pending {
		return RefundAllocation{}, ErrReconciliation
	}
	provider, ok := service.refundProvider(value.Method)
	if !ok {
		return RefundAllocation{}, ErrProviderUnavailable
	}
	now := service.clock().UTC()
	allocation := RefundAllocation{ID: uuid.NewString(), PaymentID: paymentID, AllocationID: allocationID, Amount: amount, Status: StatusRefundRequested, CreatedAt: now, UpdatedAt: now, fingerprint: fingerprint}
	if _, err := tx.Exec(ctx, `INSERT INTO payment.refund_allocations(id,payment_id,tenant_id,country,customer_identity_id,allocation_id,amount_minor,currency,status,created_at,updated_at,request_fingerprint) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$10,$11)`, allocation.ID, paymentID, scope.TenantID, scope.Country, scope.CustomerID, allocationID, amount.AmountMinor, amount.Currency, allocation.Status, now, fingerprint); err != nil {
		return RefundAllocation{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return RefundAllocation{}, err
	}
	submission, providerErr := provider.Refund(ctx, ProviderRefundRequest{TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID, AllocationID: allocationID, OrderReference: value.OrderReference, PaymentID: paymentID, ProviderReference: value.ProviderReference, ProviderTransactionReference: value.ProviderTransactionReference, Amount: amount, Reason: reason})
	// The committed intent remains unresolved if cancellation prevents recording
	// the response. Recovery reads it and waits for authority; it never posts again.
	return service.finishRefundAllocation(ctx, scope, allocation, submission, providerErr)
}
func (service *PostgresService) finishRefundAllocation(ctx context.Context, scope Scope, allocation RefundAllocation, submission ProviderRefundSubmission, providerErr error) (RefundAllocation, error) {
	tx, err := service.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return allocation, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	value, found, err := loadPostgresPayment(ctx, tx, scope, allocation.PaymentID, true)
	if err != nil || !found {
		return allocation, ErrReconciliation
	}
	current, err := scanRefundAllocation(tx.QueryRow(ctx, refundAllocationSelect+` WHERE id=$1 FOR UPDATE`, allocation.ID))
	if err != nil {
		return allocation, err
	}
	if current.Status == StatusRefunded || (current.Status == StatusRefundFailed && current.ProviderRefundReference != "") {
		return current, nil
	}
	if providerErr != nil {
		current.Status = StatusRefundFailed
	} else if (submission.Status != StatusRefundSubmitted && submission.Status != StatusRefunded) || !safeID(submission.ProviderRefundReference) {
		current.Status = StatusRefundFailed
		providerErr = ErrProviderResponse
	} else {
		current.Status = submission.Status
		current.ProviderRefundReference = submission.ProviderRefundReference
	}
	current.UpdatedAt = service.clock().UTC()
	if _, err := tx.Exec(ctx, `UPDATE payment.refund_allocations SET status=$2,provider_refund_reference=NULLIF($3,''),updated_at=$4 WHERE id=$1`, current.ID, current.Status, current.ProviderRefundReference, current.UpdatedAt); err != nil {
		return current, err
	}
	if err := completeAllocatedPayment(ctx, tx, &value, current.UpdatedAt); err != nil {
		return current, err
	}
	if err := enqueuePaymentOutcome(ctx, tx, value, current.UpdatedAt); err != nil {
		return current, err
	}
	if err := tx.Commit(ctx); err != nil {
		return current, err
	}
	return current, providerErr
}
func completeAllocatedPayment(ctx context.Context, tx pgx.Tx, value *Payment, now time.Time) error {
	var refunded int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(sum(amount_minor),0) FROM payment.refund_allocations WHERE payment_id=$1 AND status='REFUNDED'`, value.ID).Scan(&refunded); err != nil {
		return err
	}
	capacity, err := refundablePaymentCapacity(*value)
	if err != nil {
		return err
	}
	if refunded > capacity {
		return ErrReconciliation
	}
	if value.Method == MethodCOD {
		cancelled := codMoneyMinor(value.CODCancelledAmount)
		if capacity+cancelled < value.Amount.AmountMinor {
			return nil
		}
	}
	if refunded == capacity && capacity > 0 {
		value.Status = StatusRefunded
		amount := Money{AmountMinor: capacity, Currency: value.Amount.Currency}
		value.RefundAmount = &amount
		value.UpdatedAt = now
		value.AllowedActions = allowedActions(value.Status)
		return updatePostgresPayment(ctx, tx, *value, "READY")
	}
	if refunded > capacity {
		return ErrReconciliation
	}
	return nil
}

// applyAllocatedRefundEvent runs under the payment row lock, after signature and
// event replay checks. Exact provider ID wins; only the single unresolved intent
// may match a lost response. Unrelated refunds cannot settle a sibling intent.
func (service *PostgresService) applyAllocatedRefundEvent(ctx context.Context, tx pgx.Tx, value *Payment, method Method, event ProviderEvent) (bool, error) {
	if event.Status != StatusRefunded && event.Status != StatusRefundFailed {
		return false, nil
	}
	var count int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM payment.refund_allocations WHERE payment_id=$1`, value.ID).Scan(&count); err != nil {
		return false, err
	}
	if count == 0 {
		return false, nil
	}
	if value.Method != method || event.Currency != value.Amount.Currency || event.AmountMinor < 1 {
		return true, ErrReconciliation
	}
	if value.Method == MethodCOD {
		if !cashRefundEventMatches(*value, event) {
			return true, ErrReconciliation
		}
	} else {
		if !safeID(event.ProviderRefundReference) || (event.ProviderTransactionReference == "" && event.ProviderReference == "") {
			return true, ErrReconciliation
		}
		if event.ProviderTransactionReference != "" && event.ProviderTransactionReference != value.ProviderTransactionReference {
			return true, ErrReconciliation
		}
		if event.ProviderReference != "" && event.ProviderReference != value.ProviderReference {
			return true, ErrReconciliation
		}
	}
	allocation, err := scanRefundAllocation(tx.QueryRow(ctx, refundAllocationSelect+` WHERE payment_id=$1 AND (($2<>'' AND provider_refund_reference=$2) OR (status<>'REFUNDED' AND provider_refund_reference IS NULL AND amount_minor=$3)) ORDER BY provider_refund_reference NULLS LAST LIMIT 1 FOR UPDATE`, value.ID, event.ProviderRefundReference, event.AmountMinor))
	if errors.Is(err, pgx.ErrNoRows) {
		return true, ErrReconciliation
	}
	if err != nil {
		return true, err
	}
	if value.Method == MethodCOD && allocation.AllocationID != event.AllocationID {
		return true, ErrReconciliation
	}
	if allocation.Amount.AmountMinor != event.AmountMinor || allocation.Amount.Currency != event.Currency {
		return true, ErrReconciliation
	}
	if allocation.Status == StatusRefunded {
		if event.Status != StatusRefunded {
			return true, ErrInvalidTransition
		}
		return true, nil
	}
	if event.ProviderRefundReference == "" {
		return true, ErrReconciliation
	}
	if _, err := tx.Exec(ctx, `UPDATE payment.refund_allocations SET status=$2,provider_refund_reference=$3,updated_at=$4 WHERE id=$1`, allocation.ID, event.Status, event.ProviderRefundReference, service.clock().UTC()); err != nil {
		return true, err
	}
	return true, completeAllocatedPayment(ctx, tx, value, service.clock().UTC())
}
