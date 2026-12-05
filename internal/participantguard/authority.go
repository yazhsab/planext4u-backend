// Package participantguard binds new operational authorizations to the current
// governed participant lifecycle without changing historical purchased terms.
package participantguard

import (
	"context"
	"errors"
	"regexp"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

var ErrDenied = errors.New("participant is unavailable for new operations")
var ErrUnavailable = errors.New("participant operational authority is unavailable")

type Authorizer func(context.Context, pgx.Tx, string, string, ...string) error
type QueryRow interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func Ready(ctx context.Context, q QueryRow) error {
	if ctx == nil || q == nil {
		return ErrUnavailable
	}
	var ready bool
	if e := q.QueryRow(ctx, `SELECT to_regprocedure('identity.participant_is_operational(text,text,text)') IS NOT NULL`).Scan(&ready); e != nil {
		return e
	}
	if !ready {
		return ErrUnavailable
	}
	return nil
}
func Authorize(ctx context.Context, tx pgx.Tx, tenant, country string, subjects ...string) error {
	u, e := uuid.Parse(tenant)
	if ctx == nil || tx == nil || e != nil || u == uuid.Nil || u.String() != tenant || !regexp.MustCompile(`^[A-Z]{2}$`).MatchString(country) || len(subjects) == 0 || len(subjects) > 1000 {
		return ErrDenied
	}
	var isolation string
	if e = tx.QueryRow(ctx, `SHOW transaction_isolation`).Scan(&isolation); e != nil {
		return e
	}
	if isolation != "read committed" {
		return ErrUnavailable
	}
	if _, e = tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1,0))`, "commercialgeo:"+tenant); e != nil {
		return e
	}
	seen := map[string]bool{}
	for _, subject := range subjects {
		if subject == "" {
			return ErrDenied
		}
		if seen[subject] {
			continue
		}
		seen[subject] = true
		var allowed bool
		if e = tx.QueryRow(ctx, `SELECT identity.participant_is_operational($1,$2,$3)`, tenant, country, subject).Scan(&allowed); e != nil {
			return e
		}
		if !allowed {
			return ErrDenied
		}
	}
	return nil
}
