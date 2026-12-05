package booking

import (
	"context"
	"errors"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/payment"
)

func (service *PostgresService) requestCancellation(scope Scope, key, id string, revision int64, reason string) (Booking, bool, error) {
	value, replay, err := service.mutateCustomer(scope, key, id, revision, "cancel", reason, func(ctx context.Context, tx pgx.Tx, value *Booking) error {
		if value.Status != StatusPendingPayment && value.Status != StatusRequested && value.Status != StatusAccepted {
			return ErrInvalidTransition
		}
		policy, err := bookingCommercialPolicy(ctx, tx, *value)
		if err != nil {
			return err
		}
		if value.Slot.StartsAt.Sub(service.Now()) < policy.CancellationCutoff {
			return ErrPolicyDenied
		}
		service.transition(value, StatusCancelRequested, "CUSTOMER", reason)
		return nil
	})
	if err != nil {
		return Booking{}, false, err
	}
	// The cancellation decision survives any subsequent money/HTTP failure.
	// A successful immediate settlement keeps the existing synchronous contract.
	current, settleErr := service.completeCancellation(context.Background(), scope, id)
	if settleErr == nil {
		return current, replay, nil
	}
	return value, replay, nil
}

func (service *PostgresService) completeCancellation(ctx context.Context, scope Scope, id string) (Booking, error) {
	if err := ctx.Err(); err != nil {
		return Booking{}, err
	}
	value, err := service.loadBooking(ctx, service.pool, id, false)
	if err != nil {
		return Booking{}, err
	}
	if value.scope != scope {
		return Booking{}, ErrBookingNotFound
	}
	if value.Status == StatusCancelled {
		return value, nil
	}
	if value.Status != StatusCancelRequested {
		return Booking{}, ErrInvalidTransition
	}
	key := "booking-cancel-settle-" + id + "-" + strconv.FormatInt(value.Revision, 10)
	final, _, err := service.mutateCustomer(scope, key, id, value.Revision, "cancel-settle", id, func(_ context.Context, _ pgx.Tx, value *Booking) error {
		if value.Status != StatusCancelRequested {
			return ErrInvalidTransition
		}
		if err := service.compensateBooking(ctx, value, "Service booking cancelled or payment authorization expired"); err != nil {
			return err
		}
		service.transition(value, StatusCancelled, "SYSTEM", "Financial compensation intent recorded")
		return nil
	})
	return final, err
}

// RecoverCancellations resumes committed cancellation/expiry decisions. Every
// financial call uses the original source and a stable authority-owned key.
func (service *PostgresService) RecoverCancellations(ctx context.Context, limit int) (int, error) {
	if ctx == nil || limit < 1 || limit > 100 {
		return 0, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, bookingOperationTimeout)
	defer cancel()
	rows, err := service.pool.Query(ctx, `SELECT id::text,tenant_id::text,country,customer_identity_id::text FROM booking.bookings WHERE status='CANCEL_REQUESTED' ORDER BY updated_at,id LIMIT $1`, limit)
	if err != nil {
		return 0, err
	}
	type candidate struct {
		id    string
		scope Scope
	}
	items := []candidate{}
	for rows.Next() {
		var item candidate
		if err := rows.Scan(&item.id, &item.scope.TenantID, &item.scope.Country, &item.scope.CustomerID); err != nil {
			rows.Close()
			return 0, err
		}
		items = append(items, item)
	}
	rows.Close()
	if rows.Err() != nil {
		return 0, rows.Err()
	}
	count := 0
	var failure error
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return count, err
		}
		value, err := service.completeCancellation(ctx, item.scope, item.id)
		if err != nil {
			failure = ErrCreationPending
			continue
		}
		if value.Status == StatusCancelled {
			count++
		}
	}
	return count, failure
}

// ApplyProviderOutcome accepts only an already persisted, scoped payment
// authority result. Late capture reopens compensation, never an appointment.
func (service *PostgresService) ApplyProviderOutcome(ctx context.Context, event payment.Payment) error {
	if ctx == nil || !postgresUUID(event.ID) {
		return ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, bookingOperationTimeout)
	defer cancel()
	var scope Scope
	var id string
	err := service.pool.QueryRow(ctx, `SELECT id::text,tenant_id::text,country,customer_identity_id::text FROM booking.bookings WHERE payment_id=$1`, event.ID).Scan(&id, &scope.TenantID, &scope.Country, &scope.CustomerID)
	sourceFound := err == nil
	if errors.Is(err, pgx.ErrNoRows) {
		if !postgresUUID(event.OrderReference) {
			return nil
		}
		err = service.pool.QueryRow(ctx, `SELECT id::text,tenant_id::text,country,customer_identity_id::text FROM booking.creation_intents WHERE id=$1`, event.OrderReference).Scan(&id, &scope.TenantID, &scope.Country, &scope.CustomerID)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	actual, err := service.payments.Get(payment.Scope{TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID}, event.ID)
	if err != nil {
		return err
	}
	if actual.ID != event.ID || actual.OrderReference != id || actual.OrderReference != event.OrderReference || actual.Method != event.Method || actual.Amount != event.Amount {
		return ErrIdempotencyConflict
	}
	if !sourceFound {
		intent, found, err := scanCreateIntent(service.pool.QueryRow(ctx, createIntentSelect+` WHERE id=$1`, id))
		if err != nil {
			return err
		}
		if !found || intent.Scope != scope {
			return ErrIdempotencyConflict
		}
		lookup, ok := service.payments.(bookingPaymentLookup)
		if !ok {
			return payment.ErrProviderUnavailable
		}
		canonical, found, err := lookup.FindPaymentByCommand(ctx, payment.Scope{TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID}, createEffectKey(intent, "payment"))
		if err != nil {
			return err
		}
		if !found || canonical.ID != actual.ID || actual.Method != intent.Request.PaymentMethod || actual.Amount != bookingExternalAmount(intent) {
			return ErrIdempotencyConflict
		}
	}
	if !paymentCaptured(actual.Status) {
		return nil
	}
	tx, err := service.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if sourceFound {
		value, err := service.loadBooking(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if value.scope != scope || value.Payment.ID != actual.ID || value.Payment.Amount != actual.Amount {
			return ErrIdempotencyConflict
		}
		if value.Status == StatusCancelled || value.Status == StatusDeclined || value.Status == StatusPendingPayment && !service.Now().Before(value.paymentExpiresAt) {
			value.Payment = actual
			if value.Status == StatusDeclined {
				service.transition(&value, StatusDeclineRequested, "SYSTEM", "Late capture requires compensation")
			} else {
				service.transition(&value, StatusCancelRequested, "SYSTEM", "Late capture requires compensation")
			}
			if err = service.updateBooking(ctx, tx, value); err != nil {
				return err
			}
			if err = insertTimeline(ctx, tx, id, value.Timeline[len(value.Timeline)-1:]); err != nil {
				return err
			}
		}
	} else {
		// The original executor may have lost its final source write. A closed
		// expired intent must retain cancellation when later evidence arrives.
		_, err = tx.Exec(ctx, `UPDATE booking.creation_intents SET progress=jsonb_set(progress,'{CancellationRequired}','true'::jsonb),state='ACTIVE',next_attempt_at=$2,lease_token=NULL,lease_until=NULL,updated_at=$2 WHERE id=$1 AND state='CANCELLED'`, id, service.Now())
		if err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}
