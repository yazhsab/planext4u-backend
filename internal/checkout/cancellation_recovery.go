package checkout

import (
	"context"
	"errors"

	"github.com/yazhsab/planext4u-backend/internal/inventory"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

func customerCancellation(value order.Order) bool {
	if value.Status == order.StatusCancelRequested {
		return true
	}
	if value.Status != order.StatusCancelled {
		return false
	}
	for _, event := range value.Timeline {
		if event.Status == order.StatusCancelRequested && event.Actor == "CUSTOMER" {
			return true
		}
	}
	return false
}

// RecoverCancellations consumes decisions committed atomically with the source
// transition. It retains pending financial outcomes until actual settlement.
func (service *Service) RecoverCancellations(ctx context.Context, limit int) (int, error) {
	if ctx == nil || limit < 1 || limit > 100 {
		return 0, ErrInvalidRequest
	}
	queue, ok := service.deps.Orders.(order.CancellationQueue)
	if !ok {
		return 0, nil
	}
	count := 0
	var failure error
	for range limit {
		intent, found, err := queue.ClaimCancellation(ctx)
		if err != nil {
			return count, err
		}
		if !found {
			break
		}
		current, err := service.deps.Orders.Get(intent.Scope, intent.OrderID)
		done := false
		if err == nil {
			_, done, err = service.compensateCustomerCancellation(ctx, Scope{TenantID: intent.Scope.TenantID, Country: intent.Scope.Country, CustomerID: intent.Scope.CustomerID}, current)
		}
		if finishErr := queue.FinishCancellation(ctx, intent, done && err == nil); finishErr != nil {
			return count, finishErr
		}
		if done && err == nil {
			count++
		} else if err != nil {
			failure = ErrPlacementPending
		}
	}
	return count, failure
}

func (service *Service) compensateCustomerCancellation(ctx context.Context, scope Scope, current order.Order) (CancellationResult, bool, error) {
	result := CancellationResult{Order: current}
	if !customerCancellation(current) {
		return result, false, order.ErrInvalidTransition
	}
	process, exists, err := service.checkoutProcess(current.Snapshot.PaymentID)
	if err != nil {
		return result, false, err
	}
	if !exists || process.scope != scope || process.orderID != current.ID || process.reservationID != current.Snapshot.ReservationID {
		return result, false, payment.ErrReconciliation
	}
	payScope := payment.Scope{TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID}
	paid, err := service.deps.Payment.Get(payScope, current.Snapshot.PaymentID)
	if err != nil {
		return result, false, err
	}
	result.Payment = paid
	stockScope := inventory.Scope{TenantID: scope.TenantID, Country: scope.Country}
	reservation, err := service.deps.Inventory.Get(stockScope, process.reservationID)
	if err != nil {
		return result, false, err
	}
	if paid.OrderReference != reservation.OrderReference || paid.Amount.AmountMinor != current.Snapshot.Total.AmountMinor || paid.Amount.Currency != current.Snapshot.Total.Currency {
		return result, false, payment.ErrReconciliation
	}
	key := "customer-cancellation-" + current.ID
	switch reservation.State {
	case inventory.StateReserved:
		reservation, err = service.deps.Inventory.Release(stockScope, reservation.ID)
	case inventory.StateCommitted:
		reservation, _, err = service.deps.Inventory.Restock(stockScope, key+"-stock", reservation.ID, reservation.Lines)
	case inventory.StateReleased:
	default:
		err = inventory.ErrInvalidTransition
	}
	result.Inventory = reservation
	if err != nil {
		return result, false, err
	}
	if current.Snapshot.CashTender != nil {
		entry, refundErr := service.refundCash(ctx, scope, key+"-cash", current, current.Snapshot.CashTender.Amount.AmountMinor)
		if refundErr != nil {
			return result, false, refundErr
		}
		result.CashWalletRefund = entry
	}
	if process.walletDebitID != "" {
		entry, _, reverseErr := service.deps.Wallet.ReverseDebit(wallet.Scope{TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID}, key+"-wallet", process.walletDebitID, paid.OrderReference)
		if reverseErr != nil && !errors.Is(reverseErr, wallet.ErrAlreadyReversed) {
			return result, false, reverseErr
		}
		if reverseErr == nil {
			result.WalletRefund = &entry
		}
	}
	settled := false
	switch paid.Status {
	case payment.StatusCancelled, payment.StatusRefunded:
		settled = true
	case payment.StatusCaptured, payment.StatusReconciled, payment.StatusRefundRequested, payment.StatusRefundSubmitted, payment.StatusRefundFailed:
		if paid.Method == payment.MethodWallet {
			if paid.Amount.AmountMinor == 0 {
				settled = true
				break
			}
			finalizer, ok := service.deps.Payment.(payment.WalletRefundFinalizer)
			if !ok || process.walletDebitID == "" {
				return result, false, payment.ErrProviderUnavailable
			}
			paid, err = finalizer.FinalizeWalletRefund(ctx, payScope, paid.ID, process.walletDebitID, paid.Amount)
		} else if paid.Status == payment.StatusCaptured || paid.Status == payment.StatusReconciled {
			refunder, ok := service.deps.Payment.(interface {
				RequestRefundOnce(context.Context, payment.Scope, string, payment.Money, string) (payment.Payment, error)
			})
			if !ok {
				return result, false, payment.ErrProviderUnavailable
			}
			paid, err = refunder.RequestRefundOnce(ctx, payScope, paid.ID, paid.Amount, "Customer cancelled the order")
		}
		if paid.ID != "" {
			result.Payment = paid
		}
		if err != nil {
			result.RefundPending = true
			return result, false, err
		}
		settled = paid.Status == payment.StatusRefunded
	default:
		paid, err = service.deps.Payment.CancelUncaptured(payScope, paid.ID)
		if err != nil {
			return result, false, err
		}
		result.Payment = paid
		settled = paid.Status == payment.StatusCancelled
	}
	result.RefundPending = !settled
	if current.Status == order.StatusCancelRequested {
		cancelled, _, transitionErr := service.deps.Orders.Transition(orderScope(scope), key+"-source", current.ID, current.Revision, order.StatusCancelled, "PLATFORM", "Customer cancellation; financial settlement remains authoritative")
		if transitionErr != nil {
			return result, false, transitionErr
		}
		result.Order = cancelled
	}
	return result, settled, nil
}
