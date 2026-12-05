package identity

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/erasureassessment"
)

// ErasureAssessment reads identity-owned evidence for one tenant. The allowed
// countries bound access to session history.
type ErasureAssessment struct {
	repository *PostgresRepository
	tenant     string
	countries  map[string]bool
}

func NewErasureAssessment(repository *PostgresRepository, tenant string, countries []string) (*ErasureAssessment, error) {
	if repository == nil || !validSafeIdentifier(tenant, 128) || len(countries) == 0 {
		return nil, ErrInvalidConfiguration
	}
	allowed := make(map[string]bool, len(countries))
	for _, country := range countries {
		if !validCountry(country) || allowed[country] {
			return nil, ErrInvalidConfiguration
		}
		allowed[country] = true
	}
	return &ErasureAssessment{repository: repository, tenant: tenant, countries: allowed}, nil
}

const globalAssessmentSQL = `
	WITH observation AS MATERIALIZED (SELECT clock_timestamp() AS at)
	SELECT observation.at, coalesce(deletion.status,''), deletion.effective_at,
		EXISTS (SELECT 1 FROM identity.profiles p WHERE p.identity_id=i.id),
		EXISTS (SELECT 1 FROM identity.consent_evidence c WHERE c.identity_id=i.id)
	FROM identity.identities i CROSS JOIN observation
	LEFT JOIN LATERAL (
		SELECT d.status, d.effective_at
		FROM identity.account_deletion_requests d
		WHERE d.identity_id=i.id
		ORDER BY (d.status='COMPLETED') DESC, (d.status='SCHEDULED') DESC, d.requested_at DESC, d.id DESC
		LIMIT 1
	) deletion ON true
	WHERE i.tenant_id=$1 AND i.id=$2`

const sessionAssessmentSQL = `
	WITH observation AS MATERIALIZED (SELECT clock_timestamp() AS at),
	scoped_sessions AS (
		SELECT s.revoked_at, s.refresh_expires_at
		FROM identity.sessions s
		JOIN identity.identities i ON i.id=s.identity_id AND i.tenant_id=s.tenant_id
		WHERE s.tenant_id=$1 AND s.identity_id=$2 AND s.country=$3
	)
	SELECT observation.at,
		EXISTS (SELECT 1 FROM scoped_sessions),
		EXISTS (SELECT 1 FROM scoped_sessions WHERE revoked_at IS NULL AND refresh_expires_at>observation.at)
	FROM observation`

func (a *ErasureAssessment) Ready(ctx context.Context) error {
	var indexed bool
	err := a.repository.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_index
		WHERE indexrelid=to_regclass('identity.account_deletion_identity_history_idx')
		AND indrelid=to_regclass('identity.account_deletion_requests') AND indisvalid)`).Scan(&indexed)
	if err != nil || !indexed {
		return erasureassessment.ErrUnavailable
	}
	// Empty subject IDs cannot name an account. Run the exact source queries so
	// PostgreSQL checks each required column grant without observing an account.
	var observed time.Time
	var status string
	var deadline *time.Time
	var present, secondary bool
	err = a.repository.pool.QueryRow(ctx, globalAssessmentSQL, a.tenant, "").Scan(&observed, &status, &deadline, &present, &secondary)
	if !errors.Is(err, pgx.ErrNoRows) {
		return erasureassessment.ErrUnavailable
	}
	err = a.repository.pool.QueryRow(ctx, sessionAssessmentSQL, a.tenant, "", "ZZ").Scan(&observed, &present, &secondary)
	if err != nil || present || secondary {
		return erasureassessment.ErrUnavailable
	}
	return nil
}

func (a *ErasureAssessment) Assess(ctx context.Context, scope erasureassessment.Scope) (erasureassessment.Result, error) {
	if !scope.Valid() || scope.TenantID != a.tenant || (scope.Jurisdiction != erasureassessment.Global && !a.countries[scope.Jurisdiction]) {
		return erasureassessment.Result{}, erasureassessment.ErrDenied
	}
	tx, err := a.repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadOnly})
	if err != nil {
		return erasureassessment.Result{}, erasureassessment.ErrUnavailable
	}
	defer tx.Rollback(ctx)
	// Match the lock order of deletion and session writers. The read statement
	// takes its snapshot and database clock after any wait on tenant authority.
	if err = identityAuthenticationGate(ctx, tx, scope.TenantID, false); err != nil {
		return erasureassessment.Result{}, erasureassessment.ErrUnavailable
	}
	result := erasureassessment.Result{Jurisdiction: scope.Jurisdiction}
	if scope.Jurisdiction == erasureassessment.Global {
		err = assessGlobalErasure(ctx, tx, scope, &result)
	} else {
		err = assessSessionHistory(ctx, tx, scope, &result)
	}
	if err != nil {
		return erasureassessment.Result{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return erasureassessment.Result{}, erasureassessment.ErrUnavailable
	}
	result.ObservedAt = result.ObservedAt.UTC()
	return result, nil
}

func assessGlobalErasure(ctx context.Context, tx pgx.Tx, scope erasureassessment.Scope, result *erasureassessment.Result) error {
	var status string
	var effectiveAt *time.Time
	var profile, consents bool
	err := tx.QueryRow(ctx, globalAssessmentSQL, scope.TenantID, scope.SubjectID).
		Scan(&result.ObservedAt, &status, &effectiveAt, &profile, &consents)
	if errors.Is(err, pgx.ErrNoRows) {
		return erasureassessment.ErrNotFound
	}
	if err != nil {
		return erasureassessment.ErrUnavailable
	}
	lifecycle := erasureassessment.Lifecycle{}
	switch status {
	case "":
		lifecycle.State = erasureassessment.NotRequested
	case "CANCELLED":
		lifecycle.State = erasureassessment.Cancelled
	case "SCHEDULED", "COMPLETED":
		if effectiveAt == nil || effectiveAt.IsZero() {
			return erasureassessment.ErrUnavailable
		}
		deadline := effectiveAt.UTC()
		lifecycle.EffectiveAt = &deadline
		switch {
		case status == "COMPLETED":
			lifecycle.State = erasureassessment.Completed
		case deadline.After(result.ObservedAt):
			lifecycle.State = erasureassessment.RecoveryPeriod
		default:
			lifecycle.State = erasureassessment.Effective
		}
	default:
		return erasureassessment.ErrUnavailable
	}
	result.Lifecycle = &lifecycle
	result.Fields = []erasureassessment.FieldEvidence{
		{FieldID: erasureassessment.ProfileField, Present: profile, Blockers: []string{}},
		{FieldID: erasureassessment.ProviderBindingField, Present: true, Blockers: []string{}},
		{FieldID: erasureassessment.ConsentsField, Present: consents, Blockers: []string{}},
	}
	return nil
}

func assessSessionHistory(ctx context.Context, tx pgx.Tx, scope erasureassessment.Scope, result *erasureassessment.Result) error {
	var present, unrevoked bool
	err := tx.QueryRow(ctx, sessionAssessmentSQL, scope.TenantID, scope.SubjectID, scope.Jurisdiction).
		Scan(&result.ObservedAt, &present, &unrevoked)
	if err != nil {
		return erasureassessment.ErrUnavailable
	}
	evidence := erasureassessment.FieldEvidence{
		FieldID: erasureassessment.SessionHistoryField, Present: present, Blockers: []string{},
	}
	if unrevoked {
		evidence.Blockers = append(evidence.Blockers, erasureassessment.LiveSessionBlocker)
	}
	result.Fields = []erasureassessment.FieldEvidence{evidence}
	return nil
}
