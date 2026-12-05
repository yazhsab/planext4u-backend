package payment

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

type HostedInitializationAuthority interface {
	CreateWithPayerBefore(context.Context, Scope, string, string, Method, Money, Payer, time.Time) (Payment, bool, error)
}
type payerPaymentCreator interface {
	CreateWithPayer(context.Context, Scope, string, string, Method, Money, Payer) (Payment, bool, error)
}

// CreateHostedBefore requires the actual deadline-aware authority for an online
// hosted effect. Cash-on-delivery and zero/points receipts have no hosted call.
func CreateHostedBefore(ctx context.Context, creator payerPaymentCreator, scope Scope, key, ref string, method Method, amount Money, payer Payer, expires time.Time) (Payment, bool, error) {
	if method != MethodRazorpay && method != MethodPaystack {
		return creator.CreateWithPayer(ctx, scope, key, ref, method, amount, payer)
	}
	authority, ok := creator.(HostedInitializationAuthority)
	if !ok {
		return Payment{}, false, ErrProviderUnavailable
	}
	return authority.CreateWithPayerBefore(ctx, scope, key, ref, method, amount, payer, expires)
}

func (s *Service) CreateWithPayerBefore(ctx context.Context, scope Scope, key, reference string, method Method, amount Money, payer Payer, expires time.Time) (Payment, bool, error) {
	if expires.IsZero() {
		return Payment{}, false, ErrInvalidRequest
	}
	expires = expires.UTC().Truncate(time.Microsecond)
	return s.createWithPayer(ctx, scope, key, reference, method, amount, payer, &expires)
}

// CreateWithPayerBefore carries the purchased initialization deadline through
// the payment command lock and restart/retry. It never authorizes a new session
// at or after that deadline. Existing provider sessions may settle later.
func (s *PostgresService) CreateWithPayerBefore(ctx context.Context, scope Scope, key, reference string, method Method, amount Money, payer Payer, expires time.Time) (Payment, bool, error) {
	if expires.IsZero() {
		return Payment{}, false, ErrInvalidRequest
	}
	expires = expires.UTC().Truncate(time.Microsecond)
	return s.createWithPayer(ctx, scope, key, reference, method, amount, payer, &expires)
}
func (s *PostgresService) initializationDeadline(ctx context.Context, tx pgx.Tx, id string) (*time.Time, error) {
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT to_regclass('payment.initialization_authorizations') IS NOT NULL`).Scan(&exists); err != nil {
		return nil, err
	}
	if !exists {
		return nil, nil
	}
	var expiry *time.Time
	err := tx.QueryRow(ctx, `SELECT (SELECT expires_at FROM payment.initialization_authorizations WHERE payment_id=$1)`, id).Scan(&expiry)
	return expiry, err
}
func (s *PostgresService) initializeAuthorized(ctx context.Context, deadline *time.Time, provider ProviderInitializer, input ProviderInitialization) (ProviderSession, error) {
	if deadline != nil {
		if !s.clock().UTC().Before(*deadline) {
			return ProviderSession{}, ErrInvalidTransition
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, deadline.Sub(s.clock().UTC()))
		defer cancel()
	}
	if err := ctx.Err(); err != nil {
		return ProviderSession{}, err
	}
	return provider.Initialize(ctx, input)
}
