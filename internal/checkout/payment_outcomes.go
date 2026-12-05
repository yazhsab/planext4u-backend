package checkout

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/payment"
)

// ApplyProviderOutcome runs only after payment verified and durably stored the
// provider event. Food/booking authorities have their own recovery; their signed
// events must not fail because they are absent from commerce checkout processes.
func (service *Service) SetProviderOutcomeHook(hook func(context.Context, payment.Payment) error) {
	service.providerOutcomeHook = hook
}

func (service *Service) ApplyProviderOutcome(ctx context.Context, key string, value payment.Payment) error {
	if service.providerOutcomeHook != nil {
		if err := service.providerOutcomeHook(ctx, value); err != nil {
			return err
		}
	}
	if service.HasWalletRefill(value.ID) {
		if value.Status == payment.StatusCaptured || value.Status == payment.StatusReconciled {
			_, _, err := service.FinalizeProviderWalletRefill(value.ID)
			return err
		}
		return nil
	}
	process, found, err := service.checkoutProcess(value.ID)
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	current, err := service.deps.Orders.Get(order.Scope{TenantID: process.scope.TenantID, Country: process.scope.Country, CustomerID: process.scope.CustomerID}, process.orderID)
	if err != nil {
		return err
	}
	if customerCancellation(current) {
		_, _, err := service.compensateCustomerCancellation(ctx, process.scope, current)
		return err
	}
	if handled, _, restoreErr := service.restoreExpiredCheckout(ctx, process, current, value); restoreErr != nil {
		return restoreErr
	} else if handled {
		return nil
	}
	if current.Status == order.StatusPendingPayment && (value.Status == payment.StatusCaptured || value.Status == payment.StatusReconciled) {
		_, _, err := service.FinalizeProviderPayment(key, value.ID)
		return err
	}
	if current.Return != nil && returnState(current, order.StatusReturned) {
		_, _, err := service.FinalizeProviderRefund("refund-"+key, value.ID)
		if errors.Is(err, payment.ErrReconciliation) {
			return nil
		}
		return err
	}
	return nil
}
func returnState(value order.Order, state order.Status) bool {
	if value.Return == nil {
		return false
	}
	if len(value.Shipments) > 0 {
		return value.Return.Status == state
	}
	return value.Status == state
}

type captureRecovery struct {
	PaymentID, Token string
	Attempts         int
}
type captureRecoveryStore interface {
	claimCaptureRecovery(context.Context) (captureRecovery, bool, error)
	finishCaptureRecovery(context.Context, captureRecovery, bool) error
}

func (store *PostgresStore) claimCaptureRecovery(ctx context.Context) (captureRecovery, bool, error) {
	token := uuid.NewString()
	now := store.clock().UTC()
	var v captureRecovery
	err := store.pool.QueryRow(ctx, `WITH due AS(SELECT payment_id FROM commerce.checkout_processes WHERE recovery_next_at<=$1 AND (recovery_lease_until IS NULL OR recovery_lease_until<=$1) ORDER BY recovery_next_at,payment_id LIMIT 1 FOR UPDATE SKIP LOCKED)
 UPDATE commerce.checkout_processes c SET recovery_token=$2,recovery_lease_until=$3,recovery_attempts=recovery_attempts+1 FROM due d WHERE c.payment_id=d.payment_id RETURNING c.payment_id::text,c.recovery_attempts`, now, token, now.Add(time.Minute)).Scan(&v.PaymentID, &v.Attempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return v, false, nil
	}
	v.Token = token
	return v, err == nil, err
}
func (store *PostgresStore) finishCaptureRecovery(ctx context.Context, v captureRecovery, complete bool) error {
	var next any
	if !complete {
		next = store.clock().UTC().Add(time.Second * time.Duration(1<<min(v.Attempts, 8)))
	}
	result, err := store.pool.Exec(ctx, `UPDATE commerce.checkout_processes SET recovery_next_at=$1,recovery_lease_until=NULL,recovery_token=NULL WHERE payment_id=$2 AND recovery_token=$3`, next, v.PaymentID, v.Token)
	if err == nil && result.RowsAffected() != 1 {
		return ErrIdempotencyConflict
	}
	return err
}

// RecoverPayments closes the callback-before-process-save and worker-restart
// windows for newly saved checkouts/refills. Historical processes are not queued.
func (service *Service) RecoverPayments(ctx context.Context, limit int) (int, error) {
	if ctx == nil || limit < 1 || limit > 100 {
		return 0, ErrInvalidRequest
	}
	store, ok := service.store.(captureRecoveryStore)
	if !ok {
		return 0, nil
	}
	count := 0
	var failure error
	for range limit {
		candidate, found, err := store.claimCaptureRecovery(ctx)
		if err != nil {
			return count, err
		}
		if !found {
			break
		}
		process, exists, err := service.checkoutProcess(candidate.PaymentID)
		complete := false
		if err == nil && !exists {
			refill, found, loadErr := service.refillProcess(candidate.PaymentID)
			err = loadErr
			if found {
				process.scope = refill.scope
				exists = true
			}
		}
		if err == nil && exists {
			value, getErr := service.deps.Payment.Get(payment.Scope{TenantID: process.scope.TenantID, Country: process.scope.Country, CustomerID: process.scope.CustomerID}, candidate.PaymentID)
			err = getErr
			if err == nil {
				if process.orderID != "" {
					current, getOrderErr := service.deps.Orders.Get(order.Scope{TenantID: process.scope.TenantID, Country: process.scope.Country, CustomerID: process.scope.CustomerID}, process.orderID)
					if getOrderErr != nil {
						err = getOrderErr
					} else {
						if customerCancellation(current) {
							_, complete, err = service.compensateCustomerCancellation(ctx, process.scope, current)
						} else {
							handled, settled, restoreErr := service.restoreExpiredCheckout(ctx, process, current, value)
							if handled || restoreErr != nil {
								err = restoreErr
								complete = settled && restoreErr == nil
							} else if value.Method == payment.MethodCOD {
								complete = true
							} else if current.Status != order.StatusPendingPayment {
								complete = true
							} else if value.Status == payment.StatusCaptured || value.Status == payment.StatusReconciled {
								err = service.ApplyProviderOutcome(ctx, "recovery-"+value.ID, value)
								complete = err == nil
							}
						}
					}
				} else if value.Status == payment.StatusCaptured || value.Status == payment.StatusReconciled {
					err = service.ApplyProviderOutcome(ctx, "recovery-"+value.ID, value)
					complete = err == nil
				} else if value.Status == payment.StatusCancelled || value.Status == payment.StatusFailedFinal || value.Status == payment.StatusRefunded {
					complete = true
				}
			}
		}
		if err := store.finishCaptureRecovery(ctx, candidate, complete); err != nil {
			return count, err
		}
		if complete {
			count++
		}
		if err != nil {
			failure = errors.New("checkout payment recovery pending")
		}
	}
	return count, failure
}
