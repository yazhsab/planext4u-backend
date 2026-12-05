package participantguard

import (
	"context"
	"github.com/google/uuid"

	"github.com/jackc/pgx/v5"
)

// NewActivityReady exercises the exact boolean authority and its execute grant.
// Call only when the trusted paired runtime explicitly enables the new policy.
func NewActivityReady(ctx context.Context, q QueryRow) error {
	if ctx == nil || q == nil {
		return ErrUnavailable
	}
	var allowed bool
	if e := q.QueryRow(ctx, `SELECT identity.participant_can_start_activity('','','')`).Scan(&allowed); e != nil {
		return e
	}
	if allowed {
		return ErrUnavailable
	}
	return nil
}
func CheckNewActivity(ctx context.Context, q QueryRow, tenant, country, subject string) error {
	if ctx == nil || q == nil {
		return ErrUnavailable
	}
	var allowed bool
	if e := q.QueryRow(ctx, `SELECT identity.participant_can_start_activity($1,$2,$3)`, tenant, country, subject).Scan(&allowed); e != nil {
		return e
	}
	if !allowed {
		return ErrDenied
	}
	return nil
}

// AuthorizeNewActivity retains the same scope lock and read-committed boundary
// as operational enrollment. The independent function adds current deletion
// admission without changing previously earned sources or existing receipts.
func AuthorizeNewActivity(ctx context.Context, tx pgx.Tx, tenant, country string, subjects ...string) error {
	if ctx == nil || tx == nil || uuid.Validate(tenant) != nil || len(country) != 2 || country[0] < 'A' || country[0] > 'Z' || country[1] < 'A' || country[1] > 'Z' {
		return ErrDenied
	}
	if _, e := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1,0))`, "organization:"+tenant); e != nil {
		return e
	}
	if e := Authorize(ctx, tx, tenant, country, subjects...); e != nil {
		return e
	}
	for _, subject := range subjects {
		if e := CheckNewActivity(ctx, tx, tenant, country, subject); e != nil {
			return e
		}
	}
	return nil
}
