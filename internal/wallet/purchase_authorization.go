package wallet

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

func pointPurchaseExpiry(v time.Time) (time.Time, bool) {
	expiry := v.UTC().Truncate(time.Microsecond)
	return expiry, !v.IsZero() && expiry.Year() > 0 && expiry.Year() <= 9999
}

func redemptionFingerprint(source string, points int64, expiresAt *time.Time) string {
	if expiresAt == nil {
		return fmt.Sprintf("redeem\x00%s\x00%d", source, points)
	}
	return fmt.Sprintf("redeem-before\x00%s\x00%d\x00%s", source, points, expiresAt.Format(time.RFC3339Nano))
}

// PurchaseAuthorizationReady proves the restricted runtime can persist the
// original points deadline before a first debit. Historical Redeem is separate.
func (service *PostgresService) PurchaseAuthorizationReady(ctx context.Context) error {
	if ctx == nil {
		return ErrInvalidRequest
	}
	var ready bool
	err := service.pool.QueryRow(ctx, `SELECT COALESCE(has_table_privilege(to_regclass('wallet.point_purchase_authorizations'),'SELECT') AND has_table_privilege(to_regclass('wallet.point_purchase_authorizations'),'INSERT') AND EXISTS(
 SELECT 1 FROM pg_trigger WHERE tgrelid=to_regclass('wallet.ledger_entries') AND tgname='point_purchase_authorization'
 AND NOT tgisinternal AND tgenabled IN ('O','A') AND tgfoid=to_regprocedure('wallet.enforce_point_purchase_authorization()')),false)`).Scan(&ready)
	if err != nil {
		return err
	}
	if !ready {
		return ErrConsentUnavailable
	}
	return nil
}

func (service *Service) PurchaseAuthorizationReady(ctx context.Context) error {
	if ctx == nil {
		return ErrInvalidRequest
	}
	return ctx.Err()
}

// RedeemBefore binds the original deadline to the immutable command. Its check
// runs after account and credit-lot locks; PostgreSQL also checks its own clock at
// ledger insertion. A committed command remains replayable after its deadline.
func (service *PostgresService) RedeemBefore(ctx context.Context, scope Scope, key, source string, points int64, expiresAt time.Time) (LedgerEntry, bool, error) {
	expiry, valid := pointPurchaseExpiry(expiresAt)
	if ctx == nil || !valid {
		return LedgerEntry{}, false, ErrInvalidRequest
	}
	if err := service.PurchaseAuthorizationReady(ctx); err != nil {
		return LedgerEntry{}, false, err
	}
	return service.redeem(ctx, scope, key, source, points, &expiry)
}

func (service *Service) RedeemBefore(ctx context.Context, scope Scope, key, source string, points int64, expiresAt time.Time) (LedgerEntry, bool, error) {
	expiry, valid := pointPurchaseExpiry(expiresAt)
	if ctx == nil || !valid {
		return LedgerEntry{}, false, ErrInvalidRequest
	}
	return service.redeem(ctx, scope, key, source, points, &expiry)
}

func pointConsentError(err error) error {
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "23514" && pg.ConstraintName == "point_purchase_consent_deadline" {
		return ErrConsentExpired
	}
	return err
}
