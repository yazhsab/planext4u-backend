package booking

import (
	"context"
	"errors"

	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

// compensateDeclinedBooking delegates money decisions to the existing scoped,
// idempotent payment/wallet authorities. It never fabricates a settled refund.
func compensateDeclinedBooking(ctx context.Context, payments PaymentService, wallets WalletService, value *Booking) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return compensateUnfulfilledBooking(ctx, payments, wallets, value, "Service provider declined the booking")
}

func compensateUnfulfilledBooking(ctx context.Context, payments PaymentService, wallets WalletService, value *Booking, reason string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	scope := payment.Scope{TenantID: value.scope.TenantID, Country: value.scope.Country, CustomerID: value.scope.CustomerID}
	current, err := payments.Get(scope, value.Payment.ID)
	if err != nil {
		return err
	}
	if current.ID != value.Payment.ID || current.OrderReference != value.ID || current.Method != value.Payment.Method || current.Amount != value.Payment.Amount {
		return ErrIdempotencyConflict
	}
	if value.walletDebit != nil {
		if wallets == nil {
			return ErrPolicyDenied
		}
		_, _, err := wallets.ReverseDebit(wallet.Scope{TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID}, "booking-decline-"+value.ID+"-wallet", value.walletDebit.ID, value.ID)
		if err != nil && !errors.Is(err, wallet.ErrAlreadyReversed) {
			return err
		}
	}
	if value.tender != nil && current.Method == payment.MethodWallet && current.Amount.AmountMinor == 0 {
		value.Payment = current
		return nil
	}
	if current.Method == payment.MethodWallet && value.walletDebit != nil {
		if finalizer, ok := payments.(payment.WalletRefundFinalizer); ok {
			current, err = finalizer.FinalizeWalletRefund(ctx, scope, current.ID, value.walletDebit.ID, current.Amount)
			if err != nil {
				return err
			}
			value.Payment = current
			return nil
		}
	}
	switch current.Status {
	case payment.StatusCaptured, payment.StatusReconciled, payment.StatusRefundRequested, payment.StatusRefundSubmitted, payment.StatusRefundFailed, payment.StatusRefunded:
		refunder, ok := payments.(interface {
			RequestRefundOnce(context.Context, payment.Scope, string, payment.Money, string) (payment.Payment, error)
		})
		if !ok {
			return payment.ErrProviderUnavailable
		}
		amount := value.Payment.Amount
		current, err = refunder.RequestRefundOnce(ctx, scope, value.Payment.ID, amount, reason)
		if err != nil && current.Status == payment.StatusRefundFailed && current.ID == value.Payment.ID && current.RefundAmount != nil && *current.RefundAmount == amount {
			// A durable intent exists, but a transport timeout does not establish
			// whether the provider accepted it. Preserve that unresolved status.
			value.Payment = current
			return nil
		}
	case payment.StatusCancelled:
		// Already cancelled uncaptured payments require no new provider action.
	default:
		current, err = payments.CancelUncaptured(scope, value.Payment.ID)
	}
	if err != nil {
		return err
	}
	value.Payment = current
	return nil
}

func refreshDeclinedPayment(payments PaymentService, value *Booking) {
	if value.Status != StatusDeclined && value.Status != StatusCancelled {
		return
	}
	current, err := payments.Get(payment.Scope{TenantID: value.scope.TenantID, Country: value.scope.Country, CustomerID: value.scope.CustomerID}, value.Payment.ID)
	if err == nil && current.ID == value.Payment.ID && current.Amount == value.Payment.Amount && current.OrderReference == value.ID && current.Method == value.Payment.Method {
		value.Payment = current
	}
}
