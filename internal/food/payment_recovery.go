package food

import (
	"context"
	"errors"
	"net/mail"
	"time"

	"github.com/jackc/pgx/v5"
	pay "github.com/yazhsab/planext4u-backend/internal/payment"
)

// SetPayerResolver is configured at startup using the same scoped identity
// boundary as product checkout. Payer email never comes from vendor input.
func (service *PostgresService) SetPayerResolver(resolver func(context.Context, Actor) (pay.Payer, error)) {
	service.payerResolver = resolver
}

func (service *PostgresService) createFoodPayment(ctx context.Context, actor Actor, key, orderID string, method pay.Method, amount pay.Money) (pay.Payment, bool, error) {
	return service.createFoodPaymentBefore(ctx, actor, key, orderID, method, amount, time.Time{})
}

func (service *PostgresService) createFoodPaymentBefore(ctx context.Context, actor Actor, key, orderID string, method pay.Method, amount pay.Money, expiresAt time.Time) (pay.Payment, bool, error) {
	if method != pay.MethodWallet {
		if service.payerResolver == nil {
			return pay.Payment{}, false, pay.ErrProviderUnavailable
		}
		creator, ok := service.payments.(interface {
			CreateWithPayer(context.Context, pay.Scope, string, string, pay.Method, pay.Money, pay.Payer) (pay.Payment, bool, error)
		})
		if !ok {
			return pay.Payment{}, false, pay.ErrProviderUnavailable
		}
		payer, err := service.payerResolver(ctx, actor)
		if err != nil {
			return pay.Payment{}, false, err
		}
		if method == pay.MethodPaystack {
			address, err := mail.ParseAddress(payer.Email)
			if err != nil || address.Address != payer.Email || len(payer.Email) > 254 {
				return pay.Payment{}, false, pay.ErrInvalidRequest
			}
		}
		if !expiresAt.IsZero() && !service.Now().Before(expiresAt) {
			return pay.Payment{}, false, ErrPlacementCancelled
		}
		if !expiresAt.IsZero() {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, expiresAt.Sub(service.Now()))
			defer cancel()
		}
		if !expiresAt.IsZero() {
			return pay.CreateHostedBefore(ctx, creator, pay.Scope{TenantID: actor.TenantID, Country: actor.Country, CustomerID: actor.Subject}, key, orderID, method, amount, payer, expiresAt)
		}
		return creator.CreateWithPayer(ctx, pay.Scope{TenantID: actor.TenantID, Country: actor.Country, CustomerID: actor.Subject}, key, orderID, method, amount, payer)
	}
	if !expiresAt.IsZero() && !service.Now().Before(expiresAt) {
		return pay.Payment{}, false, ErrPlacementCancelled
	}
	return service.payments.Create(pay.Scope{TenantID: actor.TenantID, Country: actor.Country, CustomerID: actor.Subject}, key, orderID, method, amount)
}

func foodPaymentCaptured(status pay.Status) bool {
	return status == pay.StatusCaptured || status == pay.StatusReconciled
}

func projectFoodOrder(actor Actor, value Order) Order {
	if actor.Subject != value.CustomerID || !hasRole(actor, "CUSTOMER") || value.Status != StatusPendingPayment {
		value.Payment.ClientHandoff = nil
	}
	if value.Status == StatusPendingRestaurant && !foodPaymentCaptured(pay.Status(value.Payment.Status)) {
		value.AllowedActions = []string{}
	}
	return value
}

// ReconcilePayments observes the scoped payment authority. A browser/native
// checkout return is never evidence of capture. This also runs without an app
// request, so paid orders are released to the restaurant after process restart.
func (service *PostgresService) ReconcilePayments(ctx context.Context, limit int) (int, error) {
	if ctx == nil || limit < 1 || limit > 100 {
		return 0, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, foodOperationTimeout)
	defer cancel()
	rows, err := service.pool.Query(ctx, `SELECT id::text FROM food.orders WHERE status='PENDING_PAYMENT' ORDER BY COALESCE(last_payment_check_at,created_at),id LIMIT $1`, limit)
	if err != nil {
		return 0, err
	}
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if rows.Err() != nil {
		return 0, rows.Err()
	}
	processed := 0
	var failure error
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return processed, err
		}
		value, err := loadFoodOrder(ctx, service.pool, id, false)
		if err == nil {
			var updated Order
			updated, err = service.reconcilePayment(ctx, value)
			if err == nil && value.Status == StatusPendingPayment && updated.Status != value.Status {
				processed++
			}
		}
		if err != nil {
			failure = errors.New("food payment reconciliation pending")
		}
	}
	return processed, failure
}

func (service *PostgresService) reconcilePayment(ctx context.Context, value Order) (Order, error) {
	if value.Status != StatusPendingPayment {
		return value, nil
	}
	reader, ok := service.payments.(interface {
		Get(pay.Scope, string) (pay.Payment, error)
	})
	if !ok {
		return Order{}, pay.ErrProviderUnavailable
	}
	current, err := reader.Get(pay.Scope{TenantID: value.tenantID, Country: value.country, CustomerID: value.CustomerID}, value.Payment.Reference)
	if err != nil {
		return Order{}, err
	}
	if current.ID != value.Payment.Reference || current.OrderReference != value.ID || current.Amount != foodExternalAmount(value) || string(current.Method) != value.Payment.Method || value.paymentExpiresAt.IsZero() {
		return Order{}, pay.ErrReconciliation
	}
	// The external authority is read before opening the short food transaction.
	// Lock/re-read afterwards prevents duplicate publication or timeout races.
	tx, err := service.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return Order{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	locked, err := loadFoodOrder(ctx, tx, value.ID, true)
	if err != nil {
		return Order{}, err
	}
	if locked.Status != StatusPendingPayment {
		return locked, nil
	}
	if locked.tenantID != value.tenantID || locked.country != value.country || locked.CustomerID != value.CustomerID || locked.Payment.Reference != value.Payment.Reference {
		return Order{}, ErrConflict
	}
	oldStatus, oldPayment := locked.Status, locked.Payment.Status
	locked.Payment.Status = string(current.Status)
	now := service.Now()
	if !locked.paymentExpiresAt.After(now) || current.Status == pay.StatusFailedFinal || current.Status == pay.StatusSignatureInvalid || current.Status == pay.StatusCancelled || current.Status == pay.StatusRefunded {
		locked.Status = StatusTimedOut
		locked.RejectionReason = "Payment did not complete within its valid window"
		locked.Payment.RefundState = "PENDING"
	} else if foodPaymentCaptured(current.Status) {
		policy, err := loadFoodPolicy(ctx, tx, locked.tenantID, locked.country)
		if err != nil {
			return Order{}, err
		}
		locked.Status = StatusPendingRestaurant
		locked.AcceptBy = now.Add(policy.acceptanceTTL)
	}
	locked.AllowedActions = restaurantActions(locked.Status)
	if _, err := tx.Exec(ctx, `UPDATE food.orders SET last_payment_check_at=$1 WHERE id=$2`, now, locked.ID); err != nil {
		return Order{}, err
	}
	if oldStatus != locked.Status || oldPayment != locked.Payment.Status {
		locked.Revision++
		locked.UpdatedAt = now
		if _, err := tx.Exec(ctx, `UPDATE food.orders SET status=$1,payment_status=$2,refund_state=NULLIF($3,''),accept_by=$4,revision=$5,updated_at=$6,rejection_reason=NULLIF($7,'') WHERE id=$8`, locked.Status, locked.Payment.Status, locked.Payment.RefundState, locked.AcceptBy, locked.Revision, now, locked.RejectionReason, locked.ID); err != nil {
			return Order{}, err
		}
		if oldStatus != locked.Status {
			event := OrderEvent{Status: locked.Status, Reason: "Authoritative payment status observed", CreatedAt: now}
			locked.Timeline = append(locked.Timeline, event)
			if err := appendFoodTimeline(ctx, tx, locked.ID, []OrderEvent{event}); err != nil {
				return Order{}, err
			}
		}
		if err := queueFoodCompensation(ctx, tx, locked); err != nil {
			return Order{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return Order{}, err
	}
	if locked.Status == StatusPendingPayment {
		locked.Payment.ClientHandoff = current.ClientHandoff
	}
	return locked, nil
}
