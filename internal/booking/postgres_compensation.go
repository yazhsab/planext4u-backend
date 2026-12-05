package booking

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

func (service *PostgresService) requestProviderDecline(actor Actor, key, id string, revision int64, reason string) (Booking, bool, error) {
	// Persist the provider decision before contacting either money authority.
	value, replay, err := service.mutateActor(actor, key, id, revision, "provider-transition", string(StatusDeclined)+"\x00"+reason, func(value Booking) bool { return providerOwns(actor, value) }, func(_ context.Context, _ pgx.Tx, value *Booking) error {
		if value.Status != StatusRequested {
			return ErrInvalidTransition
		}
		service.transition(value, StatusDeclineRequested, "PROVIDER", reason)
		return nil
	})
	if err != nil {
		return Booking{}, false, err
	}
	// Do not hold an app request open while a money provider is contacted.
	// Recovery applies the intent; no accept/start action can race it.
	return value, replay, nil
}

func (service *PostgresService) completeProviderDecline(ctx context.Context, actor Actor, id string) (Booking, error) {
	value, err := service.Get(actor, id)
	if err != nil || value.Status != StatusDeclineRequested {
		return value, err
	}
	if err := ctx.Err(); err != nil {
		return Booking{}, err
	}
	final, _, err := service.mutateActor(actor, "booking-decline-settle-"+id, id, value.Revision, "provider-decline-settle", id, func(value Booking) bool { return providerOwns(actor, value) }, func(_ context.Context, _ pgx.Tx, value *Booking) error {
		if value.Status != StatusDeclineRequested {
			return ErrInvalidTransition
		}
		if err := service.compensateBooking(ctx, value, "Service provider declined the booking"); err != nil {
			return err
		}
		service.transition(value, StatusDeclined, "SYSTEM", "Provider decline compensation intent recorded")
		return nil
	})
	return final, err
}

// RecoverProviderDeclines completes persisted provider decisions without needing
// another app request. Every money operation and the final state are idempotent.
func (service *PostgresService) RecoverProviderDeclines(ctx context.Context, limit int) (int, error) {
	if ctx == nil || limit < 1 || limit > 100 {
		return 0, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	rows, err := service.pool.Query(ctx, `SELECT id::text,tenant_id::text,country,provider_id::text FROM booking.bookings WHERE status='DECLINE_REQUESTED' ORDER BY updated_at,id LIMIT $1`, limit)
	if err != nil {
		return 0, errors.New("list pending booking declines")
	}
	type pending struct {
		id    string
		actor Actor
	}
	items := []pending{}
	for rows.Next() {
		var item pending
		if err := rows.Scan(&item.id, &item.actor.TenantID, &item.actor.Country, &item.actor.Subject); err != nil {
			rows.Close()
			return 0, errors.New("read pending booking declines")
		}
		item.actor.Roles = []string{"SERVICE_VENDOR"}
		items = append(items, item)
	}
	rows.Close()
	if rows.Err() != nil {
		return 0, errors.New("read pending booking declines")
	}
	count := 0
	var failure error
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return count, err
		}
		value, err := service.completeProviderDecline(ctx, item.actor, item.id)
		if err != nil {
			failure = errors.New("booking decline compensation pending")
			continue
		}
		if value.Status == StatusDeclined {
			count++
		}
	}
	return count, failure
}
