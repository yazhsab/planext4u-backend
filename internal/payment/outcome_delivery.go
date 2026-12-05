package payment

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

var ErrOutcomePending = errors.New("payment outcome delivery pending")

type outcomeDelivery struct {
	Scope            Scope
	PaymentID, Token string
	Generation       int64
	Attempts         int
}

// enqueuePaymentOutcome is called only inside the transaction which commits
// verified financial evidence. Client request fields cannot enqueue an outcome.
func enqueuePaymentOutcome(ctx context.Context, tx pgx.Tx, value Payment, now time.Time) error {
	if !postgresPaymentScope(value.scope) || !paymentUUID(value.ID) {
		return ErrReconciliation
	}
	result, err := tx.Exec(ctx, `INSERT INTO payment.outcome_deliveries(payment_id,tenant_id,country,customer_identity_id,generation,next_attempt_at,created_at,updated_at) VALUES($1,$2,$3,$4,1,$5,$5,$5)
 ON CONFLICT(payment_id) DO UPDATE SET generation=payment.outcome_deliveries.generation+1,next_attempt_at=$5,updated_at=$5
 WHERE payment.outcome_deliveries.tenant_id=excluded.tenant_id AND payment.outcome_deliveries.country=excluded.country AND payment.outcome_deliveries.customer_identity_id=excluded.customer_identity_id`, value.ID, value.scope.TenantID, value.scope.Country, value.scope.CustomerID, now)
	if err == nil && result.RowsAffected() != 1 {
		return ErrReconciliation
	}
	return err
}

func (service *PostgresService) claimOutcome(ctx context.Context) (outcomeDelivery, bool, error) {
	now, token := service.clock().UTC(), uuid.NewString()
	var value outcomeDelivery
	err := service.pool.QueryRow(ctx, `WITH due AS (
 SELECT payment_id FROM payment.outcome_deliveries WHERE acknowledged_generation<generation AND next_attempt_at<=$1 AND (lease_until IS NULL OR lease_until<=$1) ORDER BY next_attempt_at,payment_id LIMIT 1 FOR UPDATE SKIP LOCKED)
 UPDATE payment.outcome_deliveries o SET lease_token=$2,lease_until=$3,lease_generation=generation,attempts=attempts+1,updated_at=$1 FROM due WHERE o.payment_id=due.payment_id
 RETURNING o.payment_id::text,o.tenant_id::text,o.country,o.customer_identity_id::text,o.lease_token::text,o.lease_generation,o.attempts`, now, token, now.Add(2*time.Minute)).Scan(&value.PaymentID, &value.Scope.TenantID, &value.Scope.Country, &value.Scope.CustomerID, &value.Token, &value.Generation, &value.Attempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return value, false, nil
	}
	return value, err == nil, err
}

func (service *PostgresService) finishOutcome(ctx context.Context, value outcomeDelivery, success bool) error {
	now := service.clock().UTC()
	next := now.Add(time.Second * time.Duration(1<<min(value.Attempts, 8)))
	result, err := service.pool.Exec(ctx, `UPDATE payment.outcome_deliveries SET
 acknowledged_generation=CASE WHEN $1 THEN GREATEST(acknowledged_generation,$2) ELSE acknowledged_generation END,
 next_attempt_at=CASE WHEN $1 AND generation=$2 THEN NULL WHEN generation>$2 THEN $3 ELSE $4 END,
 lease_token=NULL,lease_until=NULL,lease_generation=NULL,updated_at=$3
 WHERE payment_id=$5 AND tenant_id=$6 AND country=$7 AND customer_identity_id=$8 AND lease_token=$9 AND lease_generation=$2 AND lease_until>$3`, success, value.Generation, now, next, value.PaymentID, value.Scope.TenantID, value.Scope.Country, value.Scope.CustomerID, value.Token)
	if err == nil && result.RowsAffected() != 1 {
		return ErrOutcomePending
	}
	return err
}

// ProcessOutcomes delivers committed verified outcomes to source orchestration.
// A stable generation key survives handler failure, ACK loss and process restart.
// If another event arrives during a handler call, acknowledging the older
// generation leaves the newer one due rather than silently consuming it.
func (service *PostgresService) ProcessOutcomes(ctx context.Context, limit int, handler func(context.Context, string, Payment) error) (int, error) {
	if ctx == nil || limit < 1 || limit > 100 || handler == nil {
		return 0, ErrInvalidRequest
	}
	count := 0
	var failure error
	for range limit {
		if err := ctx.Err(); err != nil {
			return count, err
		}
		value, found, err := service.claimOutcome(ctx)
		if err != nil {
			return count, err
		}
		if !found {
			break
		}
		attempt, cancel := context.WithTimeout(ctx, paymentOperationTimeout)
		actual, found, runErr := loadPostgresPayment(attempt, service.pool, value.Scope, value.PaymentID, false)
		if runErr == nil && !found {
			runErr = ErrReconciliation
		}
		if runErr == nil {
			runErr = handler(attempt, "payment-outcome-"+value.PaymentID+"-"+strconv.FormatInt(value.Generation, 10), actual)
		}
		cancel()
		if err = service.finishOutcome(ctx, value, runErr == nil); err != nil {
			return count, err
		}
		if runErr != nil {
			failure = ErrOutcomePending
			continue
		}
		count++
	}
	return count, failure
}
