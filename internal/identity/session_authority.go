package identity

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/sessionauthority"
)

// SessionAuthority exposes only a decision for an exact authenticated scope.
// Gateway has no database credentials or grants on private identity tables.
type SessionAuthority struct {
	repository *PostgresRepository
	tenant     string
	countries  map[string]bool
}

func NewSessionAuthority(repository *PostgresRepository, tenant string, countries []string) (*SessionAuthority, error) {
	if repository == nil || !validSafeIdentifier(tenant, 128) || len(countries) < 1 || len(countries) > 32 {
		return nil, ErrInvalidConfiguration
	}
	a := &SessionAuthority{repository: repository, tenant: tenant, countries: map[string]bool{}}
	for _, c := range countries {
		if !validCountry(c) || a.countries[c] {
			return nil, ErrInvalidConfiguration
		}
		a.countries[c] = true
	}
	return a, nil
}
func (a *SessionAuthority) Ready(ctx context.Context) error {
	if e := a.repository.Ready(ctx); e != nil {
		return e
	}
	for _, q := range []string{`SELECT id,identity_id,tenant_id,country,revoked_at,refresh_expires_at FROM identity.sessions LIMIT 0`, `SELECT id,tenant_id,disabled_at FROM identity.identities LIMIT 0`, `SELECT identity_id,role FROM identity.identity_roles LIMIT 0`, `SELECT identity_id FROM identity.profiles LIMIT 0`} {
		rows, e := a.repository.pool.Query(ctx, q)
		if e != nil {
			return e
		}
		rows.Close()
		if e = rows.Err(); e != nil {
			return e
		}
	}
	return nil
}
func (a *SessionAuthority) Check(ctx context.Context, scope sessionauthority.Scope) (sessionauthority.Decision, error) {
	if !scope.Valid() || scope.TenantID != a.tenant || !a.countries[scope.Country] {
		return sessionauthority.Decision{}, sessionauthority.ErrDenied
	}
	tx, e := a.repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if e != nil {
		return sessionauthority.Decision{}, sessionauthority.ErrUnavailable
	}
	defer tx.Rollback(ctx)
	if e = identityAuthenticationGate(ctx, tx, scope.TenantID, false); e != nil {
		return sessionauthority.Decision{}, sessionauthority.ErrUnavailable
	}
	var expires, checkedAt time.Time
	var sessionActive, identityActive, deletionComplete bool
	roles := []string{}
	var due *time.Time
	// Start this statement after the tenant lock has been acquired so a lock
	// wait cannot leave the decision using a snapshot from before a writer.
	e = tx.QueryRow(ctx, `
		SELECT s.refresh_expires_at, s.revoked_at IS NULL, i.disabled_at IS NULL,
		       ARRAY(SELECT r.role FROM identity.identity_roles r WHERE r.identity_id=i.id ORDER BY r.role),
		       d.due, COALESCE(d.completed, false), clock_timestamp()
		FROM identity.sessions s
		JOIN identity.identities i ON i.id=s.identity_id AND i.tenant_id=s.tenant_id
		CROSS JOIN LATERAL (
			SELECT min(effective_at) FILTER (WHERE status='SCHEDULED') AS due,
			       bool_or(status='COMPLETED') AS completed
			FROM identity.account_deletion_requests
			WHERE identity_id=i.id AND status IN ('SCHEDULED','COMPLETED')
		) d
		WHERE s.id=$1 AND s.tenant_id=$2 AND s.identity_id=$3 AND s.country=$4
		  AND EXISTS(SELECT 1 FROM identity.profiles p WHERE p.identity_id=i.id)
	`, scope.SessionID, scope.TenantID, scope.SubjectID, scope.Country).
		Scan(&expires, &sessionActive, &identityActive, &roles, &due, &deletionComplete, &checkedAt)
	if errors.Is(e, pgx.ErrNoRows) {
		return sessionauthority.Decision{}, sessionauthority.ErrDenied
	}
	if e != nil {
		return sessionauthority.Decision{}, sessionauthority.ErrUnavailable
	}
	if !sessionActive || !identityActive || deletionComplete || !sessionauthority.RolesValid(roles) {
		return sessionauthority.Decision{}, sessionauthority.ErrDenied
	}
	if due != nil && due.Before(expires) {
		expires = *due
	}
	if !checkedAt.Before(expires) {
		return sessionauthority.Decision{}, sessionauthority.ErrDenied
	}
	return sessionauthority.Decision{Scope: scope, Allowed: true, Roles: append([]string(nil), roles...), ValidUntil: expires.UTC()}, nil
}
