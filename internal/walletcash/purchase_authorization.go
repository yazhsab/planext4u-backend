package walletcash

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/yazhsab/planext4u-backend/internal/payment"
)

func purchaseExpiry(v time.Time) (time.Time, bool) {
	return v.UTC().Truncate(time.Microsecond), !v.IsZero() && v.Year() > 0 && v.Year() <= 9999
}
func (s *Service) PurchaseAuthorizationReady(ctx context.Context) error {
	var ready bool
	err := s.pool.QueryRow(ctx, `SELECT COALESCE(has_table_privilege(to_regclass('wallet.cash_reservation_authorizations'),'SELECT') AND has_table_privilege(to_regclass('wallet.cash_reservation_authorizations'),'INSERT'),false)`).Scan(&ready)
	if err != nil {
		return err
	}
	if !ready {
		return ErrConsentUnavailable
	}
	return nil
}
func (s *Service) purchaseDeadline(ctx context.Context, tx pgx.Tx, scope Scope, id string) (*time.Time, error) {
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT to_regclass('wallet.cash_reservation_authorizations') IS NOT NULL`).Scan(&exists); err != nil {
		return nil, err
	}
	if !exists {
		return nil, nil
	}
	var expiry time.Time
	err := tx.QueryRow(ctx, `SELECT expires_at FROM wallet.cash_reservation_authorizations WHERE reservation_id=$1 AND tenant_id=$2 AND country=$3 AND customer_identity_id=$4`, id, scope.TenantID, scope.Country, scope.CustomerID).Scan(&expiry)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &expiry, nil
}

// ReserveBefore persists the original deadline atomically with the reservation.
// It does not start a timer that can release a purchase with unknown outcomes.
func (s *Service) ReserveBefore(ctx context.Context, scope Scope, key string, source Source, amount payment.Money, expiresAt time.Time) (Reservation, bool, error) {
	expiry, valid := purchaseExpiry(expiresAt)
	if !valid {
		return Reservation{}, false, ErrInvalid
	}
	return s.reserve(ctx, scope, key, source, amount, &expiry)
}

// CommitBefore checks immutable consent again after the monetary account lock.
// A committed receipt remains readable/replayable after expiry; it is not charged
// again or erased merely because the caller lost its acknowledgement.
func (s *Service) CommitBefore(ctx context.Context, scope Scope, key, id string, expiresAt time.Time) (Entry, bool, error) {
	expiry, valid := purchaseExpiry(expiresAt)
	if !valid {
		return Entry{}, false, ErrInvalid
	}
	return s.commit(ctx, scope, key, id, &expiry)
}
func cashDeadlineError(err error) error {
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "23514" && pg.ConstraintName == "cash_purchase_consent_deadline" {
		return ErrExpired
	}
	return err
}
