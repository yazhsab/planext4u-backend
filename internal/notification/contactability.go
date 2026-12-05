package notification

import (
	"context"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const recipientNotContactable = "RECIPIENT_NOT_CONTACTABLE"
const participantNotOnline = "PARTICIPANT_NOT_ONLINE"

// RecipientCheck returns a definite denial reason or an authority error.
type RecipientCheck func(context.Context) (string, error)
type ContactabilityGuard interface {
	WithContactability(context.Context, Purpose, string, string, string, func(context.Context, RecipientCheck) error) (string, error)
}
type contactabilityGateState struct {
	mu         sync.RWMutex
	configured bool
	guard      ContactabilityGuard
}

func (s *Service) SetContactabilityGuard(g ContactabilityGuard) {
	s.contactabilityGate.mu.Lock()
	defer s.contactabilityGate.mu.Unlock()
	s.contactabilityGate.configured = true
	s.contactabilityGate.guard = g
}

type admissionContextKey struct{}
type firebaseSubjectContextKey struct{}
type firebaseSubjectLookup func(context.Context) (string, error)
type marketingConsentContextKey struct{}
type marketingConsentLookup func(context.Context) (bool, error)
type providerEligibilityContextKey struct{}

type recipientAdmission struct {
	check                    RecipientCheck
	tenant, country, subject string
	firebaseSubject          firebaseSubjectLookup
}
type recipientDeniedError struct{ reason string }

func (e *recipientDeniedError) Error() string { return e.reason }

func queueAdmission(ctx context.Context) RecipientCheck {
	v, _ := ctx.Value(admissionContextKey{}).(recipientAdmission)
	return v.check
}
func (s *Service) withRecipient(ctx context.Context, purpose Purpose, tenant, country, subject string, fn func(context.Context, RecipientCheck) error) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	s.contactabilityGate.mu.RLock()
	configured, g := s.contactabilityGate.configured, s.contactabilityGate.guard
	s.contactabilityGate.mu.RUnlock()
	if configured {
		if g == nil {
			return "", ErrAuthorityUnavailable
		}
		entered := false
		reason, err := g.WithContactability(ctx, purpose, tenant, country, subject, func(ctx context.Context, check RecipientCheck) error {
			entered = true
			lookup, _ := ctx.Value(firebaseSubjectContextKey{}).(firebaseSubjectLookup)
			return fn(context.WithValue(ctx, admissionContextKey{}, recipientAdmission{check: check, tenant: tenant, country: country, subject: subject, firebaseSubject: lookup}), check)
		})
		if err != nil && !entered {
			return "", ErrAuthorityUnavailable
		}
		return reason, err
	}
	eligible, err := s.withParticipant(ctx, purpose, tenant, country, subject, func(ctx context.Context) error {
		return fn(ctx, func(context.Context) (string, error) { return "", nil })
	})
	if !eligible && err == nil {
		return participantNotOnline, nil
	}
	return "", err
}

// A dedicated authority pool avoids reborrowing a held repository connection.
// Both pools can use MaxConns=1. The same held transaction evaluates contact and
// operational authority, avoiding nested tenant-lock acquisition on other pools.
type PostgresContactabilityGuard struct{ pool *pgxpool.Pool }

func NewPostgresContactabilityGuard(pool *pgxpool.Pool) (*PostgresContactabilityGuard, error) {
	if pool == nil {
		return nil, ErrInvalidRequest
	}
	return &PostgresContactabilityGuard{pool}, nil
}
func (g *PostgresContactabilityGuard) Ready(ctx context.Context) error {
	const tenant, subject = "00000000-0000-0000-0000-000000000000", "notification-readiness-probe"
	var contactable, operational, marketing bool
	return g.pool.QueryRow(ctx, `
        SELECT identity.notification_subject_is_contactable($1,'IN',$2),
               identity.participant_is_operational($1,'IN',$2),
               identity.notification_marketing_consent($1,'IN',$2)
    `, tenant, subject).Scan(&contactable, &operational, &marketing)
}

// LegacyReady permits an explicit OFF rollout only before identity18 exists.
// It does not retroactively constrain an older binary that lacks this check.
func (g *PostgresContactabilityGuard) LegacyReady(ctx context.Context) error {
	var installed bool
	if err := g.pool.QueryRow(ctx, `SELECT to_regprocedure('identity.notification_subject_is_contactable(text,text,text)') IS NOT NULL`).Scan(&installed); err != nil {
		return err
	}
	if installed {
		return ErrAuthorityUnavailable
	}
	return nil
}
func (g *PostgresContactabilityGuard) WithContactability(ctx context.Context, purpose Purpose, tenant, country, subject string, fn func(context.Context, RecipientCheck) error) (string, error) {
	if !uuidPattern.MatchString(tenant) || !safeID(subject) || (country != "IN" && country != "NG") || !validPurpose(purpose) || fn == nil {
		return "", ErrInvalidRequest
	}
	if _, ok := ctx.Deadline(); !ok {
		return "", ErrInvalidRequest
	}
	tx, err := g.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadOnly})
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	check := func(ctx context.Context) (string, error) {
		var current bool
		if err := tx.QueryRow(ctx, `SELECT identity.notification_subject_is_contactable($1,$2,$3)`, tenant, country, subject).Scan(&current); err != nil {
			return "", err
		}
		if !current {
			return recipientNotContactable, nil
		}
		if purpose != PurposeSecurity {
			var online bool
			if err := tx.QueryRow(ctx, `SELECT identity.participant_is_operational($1,$2,$3)`, tenant, country, subject).Scan(&online); err != nil {
				return "", err
			}
			if !online {
				return participantNotOnline, nil
			}
		}
		return "", nil
	}
	reason, err := check(ctx)
	if err != nil || reason != "" {
		return reason, err
	}
	lookup := firebaseSubjectLookup(func(ctx context.Context) (string, error) {
		var uid *string
		err := tx.QueryRow(ctx, `SELECT identity.notification_firebase_recipient($1,$2,$3)`, tenant, country, subject).Scan(&uid)
		if err != nil || uid == nil {
			return "", err
		}
		return *uid, nil
	})
	ctx = context.WithValue(ctx, firebaseSubjectContextKey{}, lookup)
	if purpose == PurposeMarketing {
		consent := marketingConsentLookup(func(ctx context.Context) (bool, error) {
			var granted bool
			err := tx.QueryRow(ctx, `SELECT identity.notification_marketing_consent($1,$2,$3)`, tenant, country, subject).Scan(&granted)
			return granted, err
		})
		ctx = context.WithValue(ctx, marketingConsentContextKey{}, consent)
	}
	if err = fn(ctx, check); err != nil {
		return "", err
	}
	if err = tx.Commit(ctx); err != nil {
		return "", err
	}
	return "", nil
}

var _ ContactabilityGuard = (*PostgresContactabilityGuard)(nil)

// providerAdmission runs after device resolution/token refresh, immediately
// before network dispatch. Once dispatch starts, truthful receipts are retained.
func providerAdmission(ctx context.Context, endpoint DeviceEndpoint) error {
	a, ok := ctx.Value(admissionContextKey{}).(recipientAdmission)
	if !ok {
		return nil
	}
	if endpoint.TenantID != a.tenant || endpoint.Country != a.country || endpoint.SubjectID != a.subject {
		return &recipientDeniedError{reason: "RECIPIENT_SCOPE_MISMATCH"}
	}
	reason, err := a.check(ctx)
	if err == nil && reason == "" {
		if current, ok := ctx.Value(providerEligibilityContextKey{}).(RecipientCheck); ok {
			reason, err = current(ctx)
		}
	}
	if err != nil {
		return ErrAuthorityUnavailable
	}
	if reason != "" {
		return &recipientDeniedError{reason: reason}
	}
	return nil
}
