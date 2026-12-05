package payment

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// EnableCheckoutRecovery is startup-only. It requires the Transaction pool,
// whose runtime can read both payment and ordering. A payment-only pool still
// delivers payment operation status without checkout classification.
func (s *PostgresService) EnableCheckoutRecovery() {
	s.checkoutRecovery = true
}

const confirmedCODRecoverySQL = `CASE
 WHEN p.method='COD' AND p.operation_state='READY' AND p.status IN('AUTHORISATION_PENDING','AUTHORISED')
      AND p.order_reference<>'' THEN (
    SELECT COUNT(*)=1 AND BOOL_AND(
      o.status IN('PLACED','ACCEPTED','PACKING','READY_FOR_HANDOVER','ASSIGNED','PICKED_UP',
                  'OUT_FOR_DELIVERY','DELIVERED_PENDING_CONFIRMATION','COMPLETED')
      AND o.checkout_snapshot @> jsonb_build_object(
        'payment_method','COD','checkout_reference',p.order_reference,
        'total',jsonb_build_object('amount_minor',p.amount_minor,'currency',trim(p.currency))
      )
    )
    FROM ordering.orders o
    WHERE o.tenant_id=p.tenant_id AND o.country=p.country AND o.customer_identity_id=p.customer_identity_id
      AND o.checkout_snapshot @> jsonb_build_object('payment_id',p.id::text)
 )
 ELSE FALSE END`

func (s *PostgresService) recoverySelectSQL() string {
	fields := `SELECT p.id::text,p.status,p.created_at,p.operation_state`
	confirmed := `FALSE`
	if s.checkoutRecovery {
		confirmed = confirmedCODRecoverySQL
	}
	return fields + "," + confirmed + " FROM payment.payments p"
}

func (s *PostgresService) RecoveryReady(ctx context.Context) error {
	if ctx == nil {
		return ErrInvalidRequest
	}
	if s.recoveryCursor == nil {
		return ErrRecoveryUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, recoveryOperationTimeout)
	defer cancel()
	rows, e := s.pool.Query(ctx, s.recoverySelectSQL()+` WHERE p.tenant_id IS NOT NULL AND p.country IS NOT NULL
 AND p.customer_identity_id IS NOT NULL AND p.updated_at IS NOT NULL LIMIT 0`)
	if e != nil {
		return errors.Join(ErrRecoveryUnavailable, e)
	}
	rows.Close()
	if e = rows.Err(); e != nil {
		return errors.Join(ErrRecoveryUnavailable, e)
	}
	return nil
}
func (s *PostgresService) ListRecovery(ctx context.Context, scope Scope, r RecoveryRequest) (RecoveryPage, error) {
	if ctx == nil || !postgresPaymentScope(scope) {
		return RecoveryPage{}, ErrInvalidRequest
	}
	limit, e := recoveryBounds(r)
	if e != nil {
		return RecoveryPage{}, e
	}
	if s.recoveryCursor == nil {
		return RecoveryPage{}, ErrRecoveryUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, recoveryOperationTimeout)
	defer cancel()
	tx, e := s.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if e != nil {
		return RecoveryPage{}, errors.Join(ErrRecoveryUnavailable, e)
	}
	defer tx.Rollback(ctx)
	if _, e = tx.Exec(ctx, `SET LOCAL statement_timeout='2500ms'`); e != nil {
		return RecoveryPage{}, errors.Join(ErrRecoveryUnavailable, e)
	}
	var now time.Time
	if e = tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); e != nil {
		return RecoveryPage{}, errors.Join(ErrRecoveryUnavailable, e)
	}
	p, e := s.recoveryCursor.position(scope, r.Cursor, now.UTC())
	if e != nil {
		return RecoveryPage{}, e
	}
	if p.LastID != "" && !paymentUUID(p.LastID) {
		return RecoveryPage{}, ErrInvalidRequest
	}
	var lastID, lastCreated any
	if p.LastID != "" {
		lastID, lastCreated = p.LastID, p.LastCreated
	}
	rows, e := tx.Query(ctx, s.recoverySelectSQL()+`
 WHERE p.tenant_id=$1 AND p.country=$2 AND p.customer_identity_id=$3 AND p.created_at<=$4
 AND (p.operation_state<>'READY' OR p.status NOT IN('CAPTURED','RECONCILED','FAILED_FINAL','REFUNDED','CANCELLED') OR p.updated_at>=$5)
 AND ($6::uuid IS NULL OR(p.created_at,p.id)<($7::timestamptz,$6::uuid))
 ORDER BY p.created_at DESC,p.id DESC LIMIT $8`, scope.TenantID, scope.Country, scope.CustomerID, p.AsOf, p.AsOf.Add(-recoveryTerminalWindow), lastID, lastCreated, limit+1)
	if e != nil {
		return RecoveryPage{}, errors.Join(ErrRecoveryUnavailable, e)
	}
	items := []RecoveryEntry{}
	for rows.Next() {
		var v RecoveryEntry
		var original Status
		var operation string
		var confirmedCOD bool
		if e = rows.Scan(&v.PaymentID, &original, &v.CreatedAt, &operation, &confirmedCOD); e != nil {
			rows.Close()
			return RecoveryPage{}, errors.Join(ErrRecoveryUnavailable, e)
		}
		v.Status = recoveryStatus(original, operation)
		if confirmedCOD {
			v.Status = RecoveryCODOrderConfirmed
		}
		items = append(items, v)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return RecoveryPage{}, errors.Join(ErrRecoveryUnavailable, e)
	}
	if e = tx.Commit(ctx); e != nil {
		return RecoveryPage{}, errors.Join(ErrRecoveryUnavailable, e)
	}
	return recoveryPage(s.recoveryCursor, scope, p, items, limit)
}
