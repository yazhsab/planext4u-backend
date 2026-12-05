package checkout

import (
	"context"
	"errors"

	"github.com/yazhsab/planext4u-backend/internal/inventory"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

// restoreExpiredCheckout handles new pending checkouts whose stock hold can no
// longer be committed. A late verified capture is refunded once, never fulfilled
// against released stock. Cancellation of the order does not claim refund paid.
func (service *Service) restoreExpiredCheckout(ctx context.Context, process process, current order.Order, value payment.Payment) (bool, bool, error) {
	pending := current.Status == order.StatusPendingPayment
	cancelled := current.Status == order.StatusCancelled && current.Snapshot.WalletAllocationVersion == order.WalletAllocationPerUnit
	if !pending && !cancelled {
		return false, false, nil
	}
	stockScope := inventory.Scope{TenantID: process.scope.TenantID, Country: process.scope.Country}
	reservation, err := service.deps.Inventory.Get(stockScope, process.reservationID)
	if err != nil {
		return false, false, err
	}
	failed := value.Status == payment.StatusFailedFinal || value.Status == payment.StatusCancelled
	if pending && reservation.State == inventory.StateCommitted && !failed {
		return false, false, nil
	}
	expired := reservation.State == inventory.StateReleased || reservation.State == inventory.StateReserved && !reservation.ExpiresAt.After(service.clock().UTC())
	if !failed && !expired && !cancelled {
		return false, false, nil
	}
	if reservation.State == inventory.StateReserved {
		if _, err := service.deps.Inventory.Release(stockScope, reservation.ID); err != nil {
			return true, false, err
		}
	} else if reservation.State == inventory.StateCommitted {
		return true, false, payment.ErrReconciliation
	}
	payScope := payment.Scope{TenantID: process.scope.TenantID, Country: process.scope.Country, CustomerID: process.scope.CustomerID}
	settled := false
	switch value.Status {
	case payment.StatusCaptured, payment.StatusReconciled:
		if value.Method == payment.MethodWallet && value.Amount.AmountMinor == 0 {
			settled = true
			break
		}
		once, ok := service.deps.Payment.(interface {
			RequestRefundOnce(context.Context, payment.Scope, string, payment.Money, string) (payment.Payment, error)
		})
		if !ok {
			return true, false, payment.ErrProviderUnavailable
		}
		refunded, err := once.RequestRefundOnce(ctx, payScope, value.ID, value.Amount, "Payment arrived after checkout inventory expired")
		if err != nil && (refunded.ID != value.ID || refunded.RefundAmount == nil || *refunded.RefundAmount != value.Amount) {
			return true, false, err
		}
		settled = refunded.Status == payment.StatusRefunded
	case payment.StatusRefundRequested, payment.StatusRefundSubmitted, payment.StatusRefundFailed:
	case payment.StatusRefunded, payment.StatusCancelled:
		settled = true
	default:
		cancelled, err := service.deps.Payment.CancelUncaptured(payScope, value.ID)
		if err != nil {
			return true, false, err
		}
		settled = cancelled.Status == payment.StatusCancelled
	}
	if current.Snapshot.CashTender != nil {
		if _, err := service.refundCash(ctx, process.scope, "expired-checkout-cash-"+value.ID, current, current.Snapshot.CashTender.Amount.AmountMinor); err != nil {
			return true, false, err
		}
	}
	if process.walletDebitID != "" {
		_, _, err := service.deps.Wallet.ReverseDebit(wallet.Scope{TenantID: process.scope.TenantID, Country: process.scope.Country, CustomerID: process.scope.CustomerID}, "expired-checkout-wallet-"+value.ID, process.walletDebitID, current.ID)
		if err != nil && !errors.Is(err, wallet.ErrAlreadyReversed) {
			return true, false, err
		}
	}
	if pending {
		_, _, err = service.deps.Orders.Transition(order.Scope{TenantID: process.scope.TenantID, Country: process.scope.Country, CustomerID: process.scope.CustomerID}, "expired-checkout-order-"+value.ID, current.ID, current.Revision, order.StatusCancelled, "PLATFORM", "Checkout inventory expired; financial outcome remains authoritative")
		if err != nil {
			return true, false, err
		}
	}
	return true, settled, nil
}
