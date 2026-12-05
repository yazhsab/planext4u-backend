package booking

import (
	"context"
	"net/mail"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/payment"
)

// SetPayerResolver uses the authenticated customer's identity, never request
// body email or provider/vendor assertions, to initialize online checkout.
func (service *PostgresService) SetPayerResolver(resolver func(context.Context, Scope) (payment.Payer, error)) {
	service.payerResolver = resolver
}

func (service *PostgresService) createBookingPayment(ctx context.Context, scope Scope, key, bookingID string, method payment.Method, amount payment.Money) (payment.Payment, bool, error) {
	return service.createBookingPaymentBefore(ctx, scope, key, bookingID, method, amount, time.Time{})
}

func (service *PostgresService) createBookingPaymentBefore(ctx context.Context, scope Scope, key, bookingID string, method payment.Method, amount payment.Money, expires time.Time) (payment.Payment, bool, error) {
	if method != payment.MethodWallet {
		if service.payerResolver == nil {
			return payment.Payment{}, false, payment.ErrProviderUnavailable
		}
		creator, ok := service.payments.(interface {
			CreateWithPayer(context.Context, payment.Scope, string, string, payment.Method, payment.Money, payment.Payer) (payment.Payment, bool, error)
		})
		if !ok {
			return payment.Payment{}, false, payment.ErrProviderUnavailable
		}
		payer, err := service.payerResolver(ctx, scope)
		if err != nil {
			return payment.Payment{}, false, err
		}
		if method == payment.MethodPaystack {
			address, err := mail.ParseAddress(payer.Email)
			if err != nil || address.Address != payer.Email || len(payer.Email) > 254 {
				return payment.Payment{}, false, payment.ErrInvalidRequest
			}
		}
		if !expires.IsZero() && !service.Now().Before(expires) {
			return payment.Payment{}, false, ErrHoldExpired
		}
		if !expires.IsZero() {
			return payment.CreateHostedBefore(ctx, creator, payment.Scope{TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID}, key, bookingID, method, amount, payer, expires)
		}
		return creator.CreateWithPayer(ctx, payment.Scope{TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID}, key, bookingID, method, amount, payer)
	}
	if !expires.IsZero() && !service.Now().Before(expires) {
		return payment.Payment{}, false, ErrHoldExpired
	}
	return service.payments.Create(payment.Scope{TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID}, key, bookingID, method, amount)
}
