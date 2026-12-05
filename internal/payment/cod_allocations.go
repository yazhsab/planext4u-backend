package payment

import (
	"context"
	"errors"
	"math"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type CODAllocationSpec struct {
	ID     string `json:"id"`
	Amount Money  `json:"amount"`
}

type CODAllocation struct {
	ID        string    `json:"id"`
	PaymentID string    `json:"payment_id"`
	Amount    Money     `json:"amount"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// RegisterCODAllocations fixes the complete immutable cash split before any
// shipment is delivered or rejected. Every mutation locks the payment first,
// serializing registration, collection, cancellation and legacy payment paths.
func (service *PostgresService) RegisterCODAllocations(ctx context.Context, scope Scope, paymentID string, specs []CODAllocationSpec) error {
	if ctx == nil || !postgresPaymentScope(scope) || uuid.Validate(paymentID) != nil || len(specs) < 1 || len(specs) > 100 {
		return ErrInvalidRequest
	}
	specs = append([]CODAllocationSpec(nil), specs...)
	for index := range specs {
		id, err := uuid.Parse(specs[index].ID)
		if err != nil {
			return ErrInvalidRequest
		}
		specs[index].ID = id.String()
	}
	sort.Slice(specs, func(i, j int) bool { return specs[i].ID < specs[j].ID })
	var total int64
	currency := ""
	for index, spec := range specs {
		if uuid.Validate(spec.ID) != nil || !validMoney(spec.Amount) || (index > 0 && specs[index-1].ID == spec.ID) || spec.Amount.AmountMinor > math.MaxInt64-total {
			return ErrInvalidRequest
		}
		if currency != "" && currency != spec.Amount.Currency {
			return ErrInvalidRequest
		}
		currency = spec.Amount.Currency
		total += spec.Amount.AmountMinor
	}
	ctx, cancel := context.WithTimeout(ctx, paymentOperationTimeout)
	defer cancel()
	tx, err := service.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	payment, found, err := loadPostgresPayment(ctx, tx, scope, paymentID, true)
	if err != nil {
		return err
	}
	if !found {
		return ErrPaymentNotFound
	}
	if payment.Method != MethodCOD || payment.Amount != (Money{AmountMinor: total, Currency: currency}) {
		return ErrReconciliation
	}
	existing, err := loadCODAllocations(ctx, tx, scope, paymentID)
	if err != nil {
		return err
	}
	if len(existing) > 0 {
		if len(existing) != len(specs) {
			return ErrIdempotencyConflict
		}
		for index, spec := range specs {
			if existing[index].ID != spec.ID || existing[index].Amount != spec.Amount {
				return ErrIdempotencyConflict
			}
		}
		return tx.Commit(ctx)
	}
	if payment.Status != StatusAuthorisationPending {
		return ErrInvalidTransition
	}
	now := service.clock().UTC()
	for _, spec := range specs {
		if _, err := tx.Exec(ctx, `INSERT INTO payment.cod_allocations(payment_id,allocation_id,tenant_id,country,customer_identity_id,amount_minor,currency,status,created_at,updated_at) VALUES($1,$2,$3,$4,$5,$6,$7,'PENDING',$8,$8)`, paymentID, spec.ID, scope.TenantID, scope.Country, scope.CustomerID, spec.Amount.AmountMinor, spec.Amount.Currency, now); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// SettleCODAllocation records the exact shipment decision. A COLLECTED receipt
// means the assigned rider attested actual receipt of this immutable amount;
// it never marks uncollected sibling allocations paid. Identical replays are
// reads; a conflicting terminal decision is rejected.
func (service *PostgresService) SettleCODAllocation(ctx context.Context, scope Scope, paymentID, allocationID string, amount Money, collected bool) (CODAllocation, error) {
	if ctx == nil || !postgresPaymentScope(scope) || uuid.Validate(paymentID) != nil || uuid.Validate(allocationID) != nil || !validMoney(amount) {
		return CODAllocation{}, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, paymentOperationTimeout)
	defer cancel()
	tx, err := service.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return CODAllocation{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	payment, found, err := loadPostgresPayment(ctx, tx, scope, paymentID, true)
	if err != nil {
		return CODAllocation{}, err
	}
	if !found {
		return CODAllocation{}, ErrPaymentNotFound
	}
	if payment.Method != MethodCOD {
		return CODAllocation{}, ErrInvalidTransition
	}
	var value CODAllocation
	value.PaymentID = paymentID
	err = tx.QueryRow(ctx, `SELECT allocation_id::text,amount_minor,currency,status,created_at,updated_at FROM payment.cod_allocations WHERE payment_id=$1 AND allocation_id=$2 AND tenant_id=$3 AND country=$4 AND customer_identity_id=$5 FOR UPDATE`, paymentID, allocationID, scope.TenantID, scope.Country, scope.CustomerID).Scan(&value.ID, &value.Amount.AmountMinor, &value.Amount.Currency, &value.Status, &value.CreatedAt, &value.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return CODAllocation{}, ErrPaymentNotFound
	}
	if err != nil {
		return CODAllocation{}, err
	}
	if value.Amount != amount {
		return CODAllocation{}, ErrReconciliation
	}
	target := "CANCELLED"
	if collected {
		target = "COLLECTED"
	}
	if value.Status != "PENDING" {
		if value.Status != target {
			return CODAllocation{}, ErrIdempotencyConflict
		}
		return value, nil
	}
	if payment.Status != StatusAuthorisationPending {
		return CODAllocation{}, ErrInvalidTransition
	}
	value.Status, value.UpdatedAt = target, service.clock().UTC()
	if _, err := tx.Exec(ctx, `UPDATE payment.cod_allocations SET status=$1,updated_at=$2 WHERE payment_id=$3 AND allocation_id=$4`, target, value.UpdatedAt, paymentID, allocationID); err != nil {
		return CODAllocation{}, err
	}
	var total, collectedAmount, cancelledAmount int64
	var pending, collectedCount int
	if err := tx.QueryRow(ctx, `SELECT COALESCE(sum(amount_minor),0),COALESCE(sum(amount_minor) FILTER(WHERE status='COLLECTED'),0),COALESCE(sum(amount_minor) FILTER(WHERE status='CANCELLED'),0),count(*) FILTER(WHERE status='PENDING'),count(*) FILTER(WHERE status='COLLECTED') FROM payment.cod_allocations WHERE payment_id=$1`, paymentID).Scan(&total, &collectedAmount, &cancelledAmount, &pending, &collectedCount); err != nil {
		return CODAllocation{}, err
	}
	if total != payment.Amount.AmountMinor {
		return CODAllocation{}, ErrReconciliation
	}
	status := StatusAuthorisationPending
	if pending == 0 {
		status = StatusCancelled
		if collectedCount > 0 {
			status = StatusCaptured
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE payment.payments SET status=$1,cod_collected_minor=$2,cod_cancelled_minor=$3,updated_at=$4 WHERE id=$5`, status, collectedAmount, cancelledAmount, value.UpdatedAt, paymentID); err != nil {
		return CODAllocation{}, err
	}
	payment.Status = status
	payment.UpdatedAt = value.UpdatedAt
	payment.CODCollectedAmount = &Money{AmountMinor: collectedAmount, Currency: payment.Amount.Currency}
	payment.CODCancelledAmount = &Money{AmountMinor: cancelledAmount, Currency: payment.Amount.Currency}
	if pending == 0 && collectedAmount > 0 {
		if err := completeAllocatedPayment(ctx, tx, &payment, value.UpdatedAt); err != nil {
			return CODAllocation{}, err
		}
	}
	if err := enqueuePaymentOutcome(ctx, tx, payment, value.UpdatedAt); err != nil {
		return CODAllocation{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return CODAllocation{}, err
	}
	return value, nil
}

func loadCODAllocations(ctx context.Context, tx pgx.Tx, scope Scope, paymentID string) ([]CODAllocation, error) {
	rows, err := tx.Query(ctx, `SELECT allocation_id::text,amount_minor,currency,status,created_at,updated_at FROM payment.cod_allocations WHERE payment_id=$1 AND tenant_id=$2 AND country=$3 AND customer_identity_id=$4 ORDER BY allocation_id`, paymentID, scope.TenantID, scope.Country, scope.CustomerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	values := []CODAllocation{}
	for rows.Next() {
		var value CODAllocation
		value.PaymentID = paymentID
		if err := rows.Scan(&value.ID, &value.Amount.AmountMinor, &value.Amount.Currency, &value.Status, &value.CreatedAt, &value.UpdatedAt); err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}
