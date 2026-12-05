package checkout

import (
	"context"
	"errors"
	"strings"

	"github.com/yazhsab/planext4u-backend/internal/inventory"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

// RejectVendorOrder records the canonical rejection with its durable finance
// intent. The vendor queue must first resolve and authorize the immutable order
// ownership; this customer-scoped internal boundary is not a public callback.
// The successful result means rejection accepted, never refund completed.
func (service *Service) RejectVendorOrder(ctx context.Context, scope Scope, key, orderID string, revision int64, reason string) (order.Order, bool, error) {
	reason = strings.TrimSpace(reason)
	if ctx == nil || !validScope(scope) || !safeID(key) || len(key) < 16 || len(key) > 128 || !safeID(orderID) || revision < 1 || len(reason) < 3 || len(reason) > 500 {
		return order.Order{}, false, ErrInvalidRequest
	}
	if err := ctx.Err(); err != nil {
		return order.Order{}, false, err
	}
	return service.deps.Orders.Transition(order.Scope{TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID}, key, orderID, revision, order.StatusRejected, "VENDOR", reason)
}

// ProcessVendorRejections compensates rejected orders from durable intent rows.
// Stock and wallet mutations use stable order-based keys. External refunds are
// submitted at most once; submitted/ambiguous outcomes stay pending until a
// signed webhook or provider reconciliation supplies the actual outcome.
func (service *Service) ProcessVendorRejections(ctx context.Context, limit int) (int, error) {
	queue, supported := service.deps.Orders.(order.RejectionQueue)
	if ctx == nil || limit < 1 || limit > 100 || !supported {
		return 0, ErrInvalidRequest
	}
	completed := 0
	var firstFailure error
	for i := 0; i < limit; i++ {
		intent, found, err := queue.ClaimRejection(ctx)
		if err != nil {
			return completed, err
		}
		if !found {
			break
		}
		done, err := service.compensateVendorRejection(ctx, intent)
		if finishErr := queue.FinishRejection(ctx, intent, done && err == nil); finishErr != nil {
			return completed, finishErr
		}
		if err != nil && firstFailure == nil {
			firstFailure = errors.New("vendor rejection compensation pending; check finance reconciliation")
		}
		if done && err == nil {
			completed++
		}
	}
	return completed, firstFailure
}
func (service *Service) compensateVendorRejection(ctx context.Context, intent order.RejectionIntent) (bool, error) {
	scope := Scope{TenantID: intent.Scope.TenantID, Country: intent.Scope.Country, CustomerID: intent.Scope.CustomerID}
	current, err := service.deps.Orders.Get(intent.Scope, intent.OrderID)
	if err != nil {
		return false, err
	}
	if current.Status != order.StatusRejected {
		return false, order.ErrInvalidTransition
	}
	checkoutProcess, exists, err := service.checkoutProcess(current.Snapshot.PaymentID)
	if err != nil {
		return false, err
	}
	if !exists || checkoutProcess.scope != scope || checkoutProcess.orderID != current.ID {
		return false, payment.ErrPaymentNotFound
	}
	stableKey := "vendor-rejection-" + current.ID
	inventoryScope := inventory.Scope{TenantID: scope.TenantID, Country: scope.Country}
	reservation, err := service.deps.Inventory.Get(inventoryScope, checkoutProcess.reservationID)
	if err != nil {
		return false, err
	}
	switch reservation.State {
	case inventory.StateReserved:
		_, err = service.deps.Inventory.Release(inventoryScope, reservation.ID)
	case inventory.StateCommitted:
		_, _, err = service.deps.Inventory.Restock(inventoryScope, stableKey+"-stock", reservation.ID, reservation.Lines)
	case inventory.StateReleased:
	default:
		err = inventory.ErrInvalidTransition
	}
	if err != nil {
		return false, err
	}
	if current.Snapshot.CashTender != nil {
		if _, err := service.refundCash(ctx, scope, stableKey+"-cash", current, current.Snapshot.CashTender.Amount.AmountMinor); err != nil {
			return false, err
		}
	}
	if checkoutProcess.walletDebitID != "" {
		_, _, err = service.deps.Wallet.ReverseDebit(wallet.Scope{TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID}, stableKey+"-wallet", checkoutProcess.walletDebitID, current.ID)
		if err != nil && !errors.Is(err, wallet.ErrAlreadyReversed) {
			return false, err
		}
	}
	paymentScope := payment.Scope{TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID}
	value, err := service.deps.Payment.Get(paymentScope, current.Snapshot.PaymentID)
	if err != nil {
		return false, err
	}
	switch value.Status {
	case payment.StatusCancelled, payment.StatusRefunded:
		return true, nil
	case payment.StatusRefundRequested, payment.StatusRefundSubmitted, payment.StatusRefundFailed:
		// Do not repeat a possibly accepted provider POST. A signed callback updates
		// the payment, and a later lease finishes this intent once it is refunded.
		return false, nil
	case payment.StatusCaptured, payment.StatusReconciled:
		if value.Method == payment.MethodWallet && value.Amount.AmountMinor == 0 {
			return true, nil
		}
		refunder, supported := service.deps.Payment.(interface {
			RequestRefundOnce(context.Context, payment.Scope, string, payment.Money, string) (payment.Payment, error)
		})
		if !supported {
			return false, payment.ErrProviderUnavailable
		}
		refunded, err := refunder.RequestRefundOnce(ctx, paymentScope, value.ID, value.Amount, "Vendor rejected the order")
		return err == nil && refunded.Status == payment.StatusRefunded, err
	default:
		cancelled, err := service.deps.Payment.CancelUncaptured(paymentScope, value.ID)
		return err == nil && cancelled.Status == payment.StatusCancelled, err
	}
}
