package food

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	pay "github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/purchasetender"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

type compensationIntent struct {
	orderID, tenant, country, customer, token string
	attempts                                  int
}

func queueFoodCompensation(ctx context.Context, tx pgx.Tx, value Order) error {
	if value.Status != StatusRejected && value.Status != StatusTimedOut {
		return nil
	}
	_, err := tx.Exec(ctx, `INSERT INTO food.compensation_intents(order_id,tenant_id,country,customer_identity_id,next_attempt_at,created_at) VALUES ($1,$2,$3,$4,$5,$5) ON CONFLICT(order_id) DO NOTHING`, value.ID, value.tenantID, value.country, value.CustomerID, value.UpdatedAt)
	return err
}

// RecoverCompensations resumes durable rejection/timeout decisions. The claim is
// committed before money operations; a process restart cannot lose the intent.
// Uncertain external refunds remain pending until the payment authority resolves
// them. Automatic recovery never resubmits an ambiguous refund.
func (service *PostgresService) RecoverCompensations(ctx context.Context, limit int) (int, error) {
	if ctx == nil || limit < 1 || limit > 100 {
		return 0, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, foodOperationTimeout)
	defer cancel()
	completed := 0
	var failure error
	for range limit {
		intent, found, err := service.claimCompensation(ctx)
		if err != nil {
			return completed, err
		}
		if !found {
			break
		}
		value, err := loadFoodOrder(ctx, service.pool, intent.orderID, false)
		done := false
		if err == nil && (value.tenantID != intent.tenant || value.country != intent.country || value.CustomerID != intent.customer || (value.Status != StatusRejected && value.Status != StatusTimedOut)) {
			err = ErrConflict
		}
		if err == nil {
			done, err = compensateFood(ctx, service.payments, service.wallet, &value, service.cash)
		}
		if finishErr := service.finishCompensation(ctx, intent, value, done && err == nil); finishErr != nil {
			return completed, finishErr
		}
		if err != nil {
			failure = errors.New("food compensation pending; check finance reconciliation")
		}
		if done && err == nil {
			completed++
		}
	}
	return completed, failure
}

func (service *PostgresService) claimCompensation(ctx context.Context) (compensationIntent, bool, error) {
	now := service.Now()
	value := compensationIntent{token: uuid.NewString()}
	err := service.pool.QueryRow(ctx, `WITH candidate AS (
 SELECT order_id FROM food.compensation_intents WHERE completed_at IS NULL AND next_attempt_at<=$1 AND (lease_until IS NULL OR lease_until<=$1)
 ORDER BY next_attempt_at,created_at,order_id LIMIT 1 FOR UPDATE SKIP LOCKED)
 UPDATE food.compensation_intents c SET attempts=attempts+1,lease_token=$2,lease_until=$3 FROM candidate p WHERE c.order_id=p.order_id
 RETURNING c.order_id::text,c.tenant_id::text,c.country,c.customer_identity_id::text,c.attempts`, now, value.token, now.Add(time.Minute)).Scan(&value.orderID, &value.tenant, &value.country, &value.customer, &value.attempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return compensationIntent{}, false, nil
	}
	return value, err == nil, err
}

func (service *PostgresService) finishCompensation(ctx context.Context, intent compensationIntent, value Order, complete bool) error {
	tx, err := service.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	now := service.Now()
	var completedAt any
	if complete {
		completedAt = now
	}
	result, err := tx.Exec(ctx, `UPDATE food.compensation_intents SET completed_at=$1,next_attempt_at=$2,lease_token=NULL,lease_until=NULL WHERE order_id=$3 AND tenant_id=$4 AND country=$5 AND customer_identity_id=$6 AND lease_token=$7`, completedAt, now.Add(time.Second*time.Duration(1<<min(intent.attempts, 8))), intent.orderID, intent.tenant, intent.country, intent.customer, intent.token)
	if err != nil {
		return err
	}
	if result.RowsAffected() != 1 {
		return ErrConflict
	}
	if value.ID == intent.orderID && value.tenantID == intent.tenant && value.country == intent.country && value.CustomerID == intent.customer {
		_, err = tx.Exec(ctx, `UPDATE food.orders SET payment_status=$1,refund_state=$2,revision=revision+1,updated_at=$3 WHERE id=$4 AND tenant_id=$5 AND country=$6 AND customer_identity_id=$7 AND status IN ('REJECTED','TIMED_OUT') AND (payment_status IS DISTINCT FROM $1 OR refund_state IS DISTINCT FROM $2)`, value.Payment.Status, value.Payment.RefundState, now, intent.orderID, intent.tenant, intent.country, intent.customer)
		if err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func compensateFood(ctx context.Context, payments PaymentService, wallets WalletService, value *Order, monetary ...purchasetender.MonetaryWallet) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	reader, ok := payments.(interface {
		Get(pay.Scope, string) (pay.Payment, error)
	})
	if !ok {
		return false, pay.ErrProviderUnavailable
	}
	scope := pay.Scope{TenantID: value.tenantID, Country: value.country, CustomerID: value.CustomerID}
	current, err := reader.Get(scope, value.Payment.Reference)
	if err != nil {
		return false, err
	}
	amount := foodExternalAmount(*value)
	if current.ID != value.Payment.Reference || current.OrderReference != value.ID || current.Amount != amount || string(current.Method) != value.Payment.Method {
		return false, pay.ErrReconciliation
	}
	value.Payment.Status = string(current.Status)
	if value.tender != nil && value.tender.CashWalletApplied.AmountMinor > 0 {
		if len(monetary) != 1 || monetary[0] == nil {
			return false, pay.ErrProviderUnavailable
		}
		if err = foodOrderCashPurchase(*value).Cancel(ctx, monetary[0], value.cashProgress); err != nil {
			return false, err
		}
	}
	if value.walletDebitID != "" {
		if wallets == nil {
			return false, pay.ErrProviderUnavailable
		}
		if value.tender != nil {
			lookup, ok := wallets.(foodDebitLookup)
			if !ok {
				return false, pay.ErrProviderUnavailable
			}
			debit, found, readErr := lookup.FindDebitByCommand(ctx, wallet.Scope{TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID}, "food-place-wallet-"+value.ID)
			if readErr != nil {
				return false, readErr
			}
			if !found || debit.ID != value.walletDebitID || debit.SourceReference != value.ID || debit.Type != wallet.EntryDebit || debit.DeltaPoints != -value.tender.WalletPoints {
				return false, pay.ErrReconciliation
			}
		}
		digest := sha256.Sum256([]byte(scope.TenantID + ":" + scope.Country + ":" + scope.CustomerID + ":" + value.ID))
		key := "food-compensation-wallet-" + hex.EncodeToString(digest[:])
		_, _, err := wallets.ReverseDebit(wallet.Scope{TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID}, key, value.walletDebitID, value.ID)
		if err != nil && !errors.Is(err, wallet.ErrAlreadyReversed) {
			return false, err
		}
	}
	// A wallet-only order is compensated by the wallet authority above, without
	// pretending that an external payment provider settled a refund.
	if current.Method == pay.MethodWallet {
		if value.tender != nil && amount.AmountMinor == 0 {
			if value.tender.WalletPoints > 0 && value.walletDebitID == "" {
				return false, pay.ErrReconciliation
			}
			value.Payment.RefundState = "INTERNAL_TENDER_RETURNED"
			return true, nil
		}
		if value.walletDebitID == "" {
			return false, pay.ErrReconciliation
		}
		if finalizer, ok := payments.(pay.WalletRefundFinalizer); ok {
			current, err = finalizer.FinalizeWalletRefund(ctx, scope, current.ID, value.walletDebitID, amount)
			if err != nil {
				return false, err
			}
			value.Payment.Status = string(current.Status)
		}
		value.Payment.RefundState = "WALLET_REVERSED"
		return true, nil
	}
	switch current.Status {
	case pay.StatusCaptured, pay.StatusReconciled:
		refunder, ok := payments.(interface {
			RequestRefundOnce(context.Context, pay.Scope, string, pay.Money, string) (pay.Payment, error)
		})
		if !ok {
			return false, pay.ErrProviderUnavailable
		}
		current, err = refunder.RequestRefundOnce(ctx, scope, current.ID, amount, "Restaurant rejected or timed out the food order")
		if current.ID != value.Payment.Reference || current.OrderReference != value.ID || current.Amount != amount {
			return false, pay.ErrReconciliation
		}
	case pay.StatusRefundRequested, pay.StatusRefundSubmitted, pay.StatusRefundFailed, pay.StatusRefunded, pay.StatusCancelled:
		// Read the recorded outcome; never submit another external POST.
	default:
		current, err = payments.CancelUncaptured(scope, current.ID)
		if err != nil {
			return false, err
		}
		if current.ID != value.Payment.Reference || current.OrderReference != value.ID || current.Amount != amount {
			return false, pay.ErrReconciliation
		}
	}
	if current.Status == pay.StatusRefundRequested || current.Status == pay.StatusRefundSubmitted || current.Status == pay.StatusRefundFailed || current.Status == pay.StatusRefunded {
		if current.RefundAmount == nil || *current.RefundAmount != amount {
			return false, pay.ErrReconciliation
		}
	}
	value.Payment.Status = string(current.Status)
	switch current.Status {
	case pay.StatusRefunded:
		value.Payment.RefundState = "REFUNDED"
		return err == nil, err
	case pay.StatusCancelled:
		value.Payment.RefundState = "CANCELLED"
		return err == nil, err
	case pay.StatusRefundSubmitted:
		value.Payment.RefundState = "SUBMITTED"
	case pay.StatusRefundFailed:
		value.Payment.RefundState = "RECONCILIATION_REQUIRED"
	default:
		value.Payment.RefundState = "PENDING"
	}
	return false, err
}
