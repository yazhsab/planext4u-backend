package food

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	pay "github.com/yazhsab/planext4u-backend/internal/payment"
)

// ApplyProviderOutcome is invoked only after the payment authority has verified
// and durably applied a provider event. Unknown orders belong to another domain.
// A late capture reopens compensation for an already timed-out/rejected order;
// it never revives the restaurant queue or trusts a client-return boolean.
func (service *PostgresService) ApplyProviderOutcome(ctx context.Context, event pay.Payment) error {
	if ctx == nil {
		return ErrInvalidRequest
	}
	if !postgresFoodUUID(event.OrderReference) || !postgresFoodUUID(event.ID) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, foodOperationTimeout)
	defer cancel()
	value, err := loadFoodOrder(ctx, service.pool, event.OrderReference, false)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if value.Payment.Reference != event.ID {
		return nil
	}
	reader, ok := service.payments.(interface {
		Get(pay.Scope, string) (pay.Payment, error)
	})
	if !ok {
		return pay.ErrProviderUnavailable
	}
	current, err := reader.Get(pay.Scope{TenantID: value.tenantID, Country: value.country, CustomerID: value.CustomerID}, event.ID)
	if err != nil {
		return err
	}
	if current.ID != event.ID || current.OrderReference != value.ID || current.Amount != foodExternalAmount(value) || string(current.Method) != value.Payment.Method {
		return pay.ErrReconciliation
	}
	if value.Status == StatusPendingPayment {
		_, err = service.reconcilePayment(ctx, value)
		return err
	}
	if value.Status != StatusRejected && value.Status != StatusTimedOut {
		return nil
	}
	if current.Status == pay.StatusRefunded && value.Payment.RefundState == "REFUNDED" {
		return nil
	}
	switch current.Status {
	case pay.StatusCaptured, pay.StatusReconciled, pay.StatusRefundRequested, pay.StatusRefundSubmitted, pay.StatusRefundFailed, pay.StatusRefunded:
	default:
		return nil
	}
	tx, err := service.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err = queueFoodCompensation(ctx, tx, value); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE food.compensation_intents SET completed_at=NULL,next_attempt_at=$1 WHERE order_id=$2 AND tenant_id=$3 AND country=$4 AND customer_identity_id=$5`, service.Now(), value.ID, value.tenantID, value.country, value.CustomerID)
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}
