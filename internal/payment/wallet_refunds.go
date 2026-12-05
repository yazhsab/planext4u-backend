package payment

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

type WalletRefundFinalizer interface {
	FinalizeWalletRefund(context.Context, Scope, string, string, Money) (Payment, error)
}
type walletRefundEvidence struct {
	DebitID, Source, Digest string
	Points                  int64
	ReversalIDs             []string
}

// SetWalletRefundAuthority is startup wiring to the original points ledger.
// Requests can select a debit ID, but cannot supply their own proof of reversal.
func (service *PostgresService) SetWalletRefundAuthority(authority wallet.DebitRefundAuthority) error {
	if authority == nil {
		return ErrInvalidRequest
	}
	service.walletRefundAuthority = authority
	return nil
}
func (service *Service) SetWalletRefundAuthority(authority wallet.DebitRefundAuthority) error {
	if authority == nil {
		return ErrInvalidRequest
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	service.walletRefundAuthority = authority
	return nil
}

func walletRefundProof(ctx context.Context, authority wallet.DebitRefundAuthority, scope Scope, value Payment, debitID string, amount Money) (walletRefundEvidence, error) {
	if authority == nil {
		return walletRefundEvidence{}, ErrProviderUnavailable
	}
	if value.Method != MethodWallet || value.Amount != amount || value.OrderReference == "" || value.RefundAmount != nil && *value.RefundAmount != amount {
		return walletRefundEvidence{}, ErrReconciliation
	}
	switch value.Status {
	case StatusCaptured, StatusReconciled, StatusRefundRequested, StatusRefundSubmitted, StatusRefundFailed, StatusRefunded:
	default:
		return walletRefundEvidence{}, ErrInvalidTransition
	}
	walletScope := wallet.Scope{TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID}
	receipt, err := authority.VerifyFullDebitRefund(ctx, walletScope, debitID, value.OrderReference)
	if err != nil {
		return walletRefundEvidence{}, ErrReconciliation
	}
	if !wallet.ValidFullDebitRefund(receipt, walletScope, debitID, value.OrderReference) {
		return walletRefundEvidence{}, ErrReconciliation
	}
	evidence := walletRefundEvidence{DebitID: debitID, Source: value.OrderReference, Points: -receipt.Debit.DeltaPoints}
	for _, reversal := range receipt.Reversals {
		evidence.ReversalIDs = append(evidence.ReversalIDs, reversal.ID)
	}
	sort.Strings(evidence.ReversalIDs)
	payload, _ := json.Marshal(struct {
		Scope     Scope
		PaymentID string
		Amount    Money
		Evidence  walletRefundEvidence
	}{scope, value.ID, amount, evidence})
	digest := sha256.Sum256(payload)
	evidence.Digest = hex.EncodeToString(digest[:])
	return evidence, nil
}

func (service *PostgresService) FinalizeWalletRefund(ctx context.Context, scope Scope, paymentID, debitID string, amount Money) (Payment, error) {
	if ctx == nil || !postgresPaymentScope(scope) || !paymentUUID(paymentID) || !paymentUUID(debitID) || !validMoney(amount) {
		return Payment{}, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, paymentOperationTimeout)
	defer cancel()
	current, err := service.Get(scope, paymentID)
	if err != nil {
		return Payment{}, err
	}
	evidence, err := walletRefundProof(ctx, service.walletRefundAuthority, scope, current, debitID, amount)
	if err != nil {
		return Payment{}, err
	}
	tx, err := service.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return Payment{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	value, found, err := loadPostgresPayment(ctx, tx, scope, paymentID, true)
	if err != nil {
		return Payment{}, err
	}
	if !found {
		return Payment{}, ErrPaymentNotFound
	}
	if value.Method != MethodWallet || value.Amount != amount || value.OrderReference != evidence.Source || value.RefundAmount != nil && *value.RefundAmount != amount {
		return Payment{}, ErrReconciliation
	}
	switch value.Status {
	case StatusCaptured, StatusReconciled, StatusRefundRequested, StatusRefundSubmitted, StatusRefundFailed, StatusRefunded:
	default:
		return Payment{}, ErrInvalidTransition
	}
	var allocated bool
	if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM payment.refund_allocations WHERE payment_id=$1) OR EXISTS(SELECT 1 FROM payment.cod_allocations WHERE payment_id=$1)`, paymentID).Scan(&allocated); err != nil {
		return Payment{}, err
	}
	if allocated {
		return Payment{}, ErrInvalidTransition
	}
	_, err = tx.Exec(ctx, `INSERT INTO payment.wallet_refund_receipts(payment_id,tenant_id,country,customer_identity_id,debit_entry_id,source_reference,points,amount_minor,currency,receipt_digest,reversal_entry_ids,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12) ON CONFLICT DO NOTHING`, paymentID, scope.TenantID, scope.Country, scope.CustomerID, debitID, evidence.Source, evidence.Points, amount.AmountMinor, amount.Currency, evidence.Digest, evidence.ReversalIDs, service.clock().UTC())
	if err != nil {
		return Payment{}, err
	}
	var matches bool
	err = tx.QueryRow(ctx, `SELECT tenant_id=$2 AND country=$3 AND customer_identity_id=$4 AND debit_entry_id=$5 AND source_reference=$6 AND points=$7 AND amount_minor=$8 AND currency=$9 AND receipt_digest=$10 AND reversal_entry_ids=$11 FROM payment.wallet_refund_receipts WHERE payment_id=$1`, paymentID, scope.TenantID, scope.Country, scope.CustomerID, debitID, evidence.Source, evidence.Points, amount.AmountMinor, amount.Currency, evidence.Digest, evidence.ReversalIDs).Scan(&matches)
	if err != nil || !matches {
		return Payment{}, ErrReconciliation
	}
	if value.Status == StatusRefunded {
		return value, tx.Commit(ctx)
	}
	value.Status, value.RefundAmount, value.UpdatedAt = StatusRefunded, &amount, service.clock().UTC()
	value.AllowedActions = allowedActions(value.Status)
	if err = updatePostgresPayment(ctx, tx, value, "READY"); err != nil {
		return Payment{}, err
	}
	if err = enqueuePaymentOutcome(ctx, tx, value, value.UpdatedAt); err != nil {
		return Payment{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return Payment{}, err
	}
	return value, nil
}

func (service *Service) FinalizeWalletRefund(ctx context.Context, scope Scope, paymentID, debitID string, amount Money) (Payment, error) {
	if ctx == nil || !validScope(scope) || !safeID(paymentID) || !safeID(debitID) || !validMoney(amount) {
		return Payment{}, ErrInvalidRequest
	}
	if err := ctx.Err(); err != nil {
		return Payment{}, err
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	value, found := service.payments[paymentID]
	if !found || value.scope != scope {
		return Payment{}, ErrPaymentNotFound
	}
	evidence, err := walletRefundProof(ctx, service.walletRefundAuthority, scope, value, debitID, amount)
	if err != nil {
		return Payment{}, err
	}
	for id, previous := range service.walletRefundReceipts {
		if previous.DebitID == debitID && id != paymentID {
			return Payment{}, ErrReconciliation
		}
	}
	if previous, exists := service.walletRefundReceipts[paymentID]; exists && previous.Digest != evidence.Digest {
		return Payment{}, ErrReconciliation
	}
	if service.walletRefundReceipts == nil {
		service.walletRefundReceipts = map[string]walletRefundEvidence{}
	}
	service.walletRefundReceipts[paymentID] = evidence
	value.Status, value.RefundAmount, value.UpdatedAt = StatusRefunded, &amount, service.clock().UTC()
	value.AllowedActions = allowedActions(value.Status)
	service.payments[paymentID] = clonePayment(value)
	return clonePayment(value), nil
}
