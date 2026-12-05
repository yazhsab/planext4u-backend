package identity

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// DeletionStatus reports the original schedule. Nil means no prior request.
// Scheduling/cancellation affect the whole identity, including its other countries.
type DeletionStatus struct {
	Request *DeletionRequest `json:"request"`
}

type TrustedDeletionRepository interface {
	RequestTrustedDeletion(context.Context, TrustedIdentity, DeletionRequest) (DeletionRequest, error)
	CurrentDeletion(context.Context, TrustedIdentity, time.Time) (DeletionStatus, error)
	CancelDeletion(context.Context, TrustedIdentity, string, time.Time) (DeletionRequest, error)
}

func (s *Service) DeletionStatus(ctx context.Context, trusted TrustedIdentity) (DeletionStatus, error) {
	if _, _, err := s.Principal(ctx, trusted); err != nil {
		return DeletionStatus{}, err
	}
	r, ok := s.repository.(TrustedDeletionRepository)
	if !ok {
		return DeletionStatus{}, ErrProviderUnavailable
	}
	return r.CurrentDeletion(ctx, trusted, s.now().UTC())
}
func (s *Service) CancelDeletion(ctx context.Context, trusted TrustedIdentity, id string) (DeletionRequest, error) {
	if !validSafeIdentifier(id, 128) {
		return DeletionRequest{}, ErrInvalidInput
	}
	if _, _, err := s.Principal(ctx, trusted); err != nil {
		return DeletionRequest{}, err
	}
	r, ok := s.repository.(TrustedDeletionRepository)
	if !ok {
		return DeletionRequest{}, ErrProviderUnavailable
	}
	return r.CancelDeletion(ctx, trusted, id, s.now().UTC())
}

// Revalidate the exact live session after the shared tenant authority lock has
// settled. Database time governs both session expiry and cancellation deadlines.
func (r *PostgresRepository) deletionTransaction(ctx context.Context, t TrustedIdentity) (pgx.Tx, error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return nil, fmt.Errorf("begin deletion authority: %w", err)
	}
	fail := func(err error) (pgx.Tx, error) { _ = tx.Rollback(ctx); return nil, err }
	if err = identityAuthenticationGate(ctx, tx, t.TenantID, true); err != nil {
		return fail(err)
	}
	if err = validateDeletionSession(ctx, tx, t); err != nil {
		return fail(err)
	}
	return tx, nil
}
func validateDeletionSession(ctx context.Context, tx pgx.Tx, t TrustedIdentity) error {
	a, s, err := loadPrincipalSession(ctx, tx, t.Session)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrSessionInvalid
	}
	if err != nil {
		return err
	}
	var now time.Time
	if err = tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return fmt.Errorf("read deletion authority clock: %w", err)
	}
	if s.RevokedAt != nil || !now.Before(s.RefreshExpires) {
		return ErrSessionInvalid
	}
	if a.DisabledAt != nil || a.ID != t.Subject || s.IdentityID != t.Subject || a.TenantID != t.TenantID || s.TenantID != t.TenantID || s.Country != t.Country {
		return ErrForbidden
	}
	return rejectEffectiveDeletion(ctx, tx, t.Subject)
}

const deletionColumns = `id,identity_id,status,reason,requested_at,effective_at`

func scanDeletion(row pgx.Row) (DeletionRequest, error) {
	var d DeletionRequest
	err := row.Scan(&d.ID, &d.IdentityID, &d.Status, &d.Reason, &d.RequestedAt, &d.EffectiveAt)
	return d, err
}

func (r *PostgresRepository) RequestTrustedDeletion(ctx context.Context, t TrustedIdentity, d DeletionRequest) (DeletionRequest, error) {
	tx, err := r.deletionTransaction(ctx, t)
	if err != nil {
		return DeletionRequest{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Replays preserve the request ID and original deadline. A supplied updated
	// reason follows the existing API behavior without restarting the recovery period.
	existing, err := scanDeletion(tx.QueryRow(ctx, `SELECT `+deletionColumns+` FROM identity.account_deletion_requests WHERE identity_id=$1 AND status='SCHEDULED'`, t.Subject))
	if err == nil {
		if existing.Reason != d.Reason {
			if _, err = tx.Exec(ctx, `UPDATE identity.account_deletion_requests SET reason=$2 WHERE id=$1`, existing.ID, d.Reason); err != nil {
				return DeletionRequest{}, fmt.Errorf("update scheduled deletion reason: %w", err)
			}
			existing.Reason = d.Reason
			var changedAt time.Time
			if err = tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&changedAt); err != nil {
				return DeletionRequest{}, err
			}
			if err = insertSecurityEvent(ctx, tx, "ACCOUNT_DELETION_REASON_UPDATED", t.Subject, t.Session, "", "", "SCHEDULED", changedAt); err != nil {
				return DeletionRequest{}, err
			}
		}
		if err = validateDeletionSession(ctx, tx, t); err != nil {
			return DeletionRequest{}, err
		}
		return existing, tx.Commit(ctx)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return DeletionRequest{}, fmt.Errorf("read scheduled deletion: %w", err)
	}
	if err = tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&d.RequestedAt); err != nil {
		return DeletionRequest{}, err
	}
	d.IdentityID = t.Subject
	d.Status = "SCHEDULED"
	d.EffectiveAt = d.RequestedAt.Add(30 * 24 * time.Hour)
	d, err = scanDeletion(tx.QueryRow(ctx, `INSERT INTO identity.account_deletion_requests(id,identity_id,status,reason,requested_at,effective_at)VALUES($1,$2,$3,$4,$5,$6)RETURNING `+deletionColumns, d.ID, d.IdentityID, d.Status, d.Reason, d.RequestedAt, d.EffectiveAt))
	if err != nil {
		return DeletionRequest{}, fmt.Errorf("schedule trusted deletion: %w", err)
	}
	if err = insertSecurityEvent(ctx, tx, "ACCOUNT_DELETION_REQUESTED", t.Subject, t.Session, "", "", "SCHEDULED", d.RequestedAt); err != nil {
		return DeletionRequest{}, err
	}
	if err = validateDeletionSession(ctx, tx, t); err != nil {
		return DeletionRequest{}, err
	}
	return d, tx.Commit(ctx)
}
func (r *PostgresRepository) CurrentDeletion(ctx context.Context, t TrustedIdentity, _ time.Time) (DeletionStatus, error) {
	tx, err := r.deletionTransaction(ctx, t)
	if err != nil {
		return DeletionStatus{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	d, err := scanDeletion(tx.QueryRow(ctx, `SELECT `+deletionColumns+` FROM identity.account_deletion_requests WHERE identity_id=$1 ORDER BY (status='SCHEDULED')DESC,requested_at DESC,id DESC LIMIT 1`, t.Subject))
	result := DeletionStatus{}
	if err == nil {
		result.Request = &d
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return result, fmt.Errorf("read current deletion: %w", err)
	}
	if err = validateDeletionSession(ctx, tx, t); err != nil {
		return DeletionStatus{}, err
	}
	return result, tx.Commit(ctx)
}
func (r *PostgresRepository) CancelDeletion(ctx context.Context, t TrustedIdentity, id string, _ time.Time) (DeletionRequest, error) {
	tx, err := r.deletionTransaction(ctx, t)
	if err != nil {
		return DeletionRequest{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	d, err := scanDeletion(tx.QueryRow(ctx, `SELECT `+deletionColumns+` FROM identity.account_deletion_requests WHERE id=$1 AND identity_id=$2 FOR UPDATE`, id, t.Subject))
	if errors.Is(err, pgx.ErrNoRows) {
		return DeletionRequest{}, ErrNotFound
	}
	if err != nil {
		return DeletionRequest{}, fmt.Errorf("read cancellation source: %w", err)
	}
	if d.Status == "CANCELLED" {
		if err = validateDeletionSession(ctx, tx, t); err != nil {
			return DeletionRequest{}, err
		}
		return d, tx.Commit(ctx)
	}
	// The predicate is evaluated after row/tenant waits; client/app clocks cannot
	// postpone the deadline and the original row is never replaced or removed.
	d, err = scanDeletion(tx.QueryRow(ctx, `UPDATE identity.account_deletion_requests SET status='CANCELLED' WHERE id=$1 AND identity_id=$2 AND status='SCHEDULED' AND effective_at>clock_timestamp() RETURNING `+deletionColumns, id, t.Subject))
	if errors.Is(err, pgx.ErrNoRows) {
		return DeletionRequest{}, ErrForbidden
	}
	if err != nil {
		return DeletionRequest{}, fmt.Errorf("cancel account deletion: %w", err)
	}
	var now time.Time
	if err = tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return DeletionRequest{}, err
	}
	if !now.Before(d.EffectiveAt) {
		return DeletionRequest{}, ErrForbidden
	}
	if err = insertSecurityEvent(ctx, tx, "ACCOUNT_DELETION_CANCELLED", t.Subject, t.Session, "", "", "CANCELLED", now); err != nil {
		return DeletionRequest{}, err
	}
	if err = validateDeletionSession(ctx, tx, t); err != nil {
		return DeletionRequest{}, err
	}
	return d, tx.Commit(ctx)
}

func (r *MemoryRepository) validateDeletionSessionLocked(t TrustedIdentity, now time.Time) error {
	s, ok := r.sessions[t.Session]
	if !ok || s.RevokedAt != nil || !now.Before(s.RefreshExpires) {
		return ErrSessionInvalid
	}
	a, ok := r.identities[s.IdentityID]
	if !ok || a.DisabledAt != nil || r.deletionEffectiveLocked(a.ID, now) || a.ID != t.Subject || a.TenantID != t.TenantID || s.TenantID != t.TenantID || s.Country != t.Country {
		return ErrForbidden
	}
	return nil
}
func (r *MemoryRepository) RequestTrustedDeletion(_ context.Context, t TrustedIdentity, d DeletionRequest) (DeletionRequest, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.validateDeletionSessionLocked(t, d.RequestedAt); err != nil {
		return DeletionRequest{}, err
	}
	if old, ok := r.deletions[t.Subject]; ok && old.Status == "SCHEDULED" {
		if old.Reason != d.Reason {
			old.Reason = d.Reason
			r.deletions[t.Subject] = old
			if r.deletionHistory == nil {
				r.deletionHistory = make(map[string]DeletionRequest)
			}
			r.deletionHistory[old.ID] = old
			r.appendAudit(AuditEvent{ID: old.ID, Type: "ACCOUNT_DELETION_REASON_UPDATED", IdentityID: t.Subject, SessionID: t.Session, Outcome: "SCHEDULED", OccurredAt: d.RequestedAt, SecurityEvent: true})
		}
		return old, nil
	}
	d.IdentityID = t.Subject
	d.Status = "SCHEDULED"
	d.EffectiveAt = d.RequestedAt.Add(30 * 24 * time.Hour)
	r.deletions[t.Subject] = d
	if r.deletionHistory == nil {
		r.deletionHistory = make(map[string]DeletionRequest)
	}
	r.deletionHistory[d.ID] = d
	r.appendAudit(AuditEvent{ID: d.ID, Type: "ACCOUNT_DELETION_REQUESTED", IdentityID: t.Subject, SessionID: t.Session, Outcome: "SCHEDULED", OccurredAt: d.RequestedAt, SecurityEvent: true})
	return d, nil
}
func (r *MemoryRepository) CurrentDeletion(_ context.Context, t TrustedIdentity, now time.Time) (DeletionStatus, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if err := r.validateDeletionSessionLocked(t, now); err != nil {
		return DeletionStatus{}, err
	}
	d, ok := r.deletions[t.Subject]
	if !ok {
		return DeletionStatus{}, nil
	}
	return DeletionStatus{Request: &d}, nil
}
func (r *MemoryRepository) CancelDeletion(_ context.Context, t TrustedIdentity, id string, now time.Time) (DeletionRequest, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.validateDeletionSessionLocked(t, now); err != nil {
		return DeletionRequest{}, err
	}
	d, ok := r.deletions[t.Subject]
	if !ok || d.ID != id {
		old, exists := r.deletionHistory[id]
		if exists && old.IdentityID == t.Subject && old.Status == "CANCELLED" {
			return old, nil
		}
		return DeletionRequest{}, ErrNotFound
	}
	if d.Status == "CANCELLED" {
		return d, nil
	}
	if d.Status != "SCHEDULED" || !now.Before(d.EffectiveAt) {
		return DeletionRequest{}, ErrForbidden
	}
	d.Status = "CANCELLED"
	r.deletions[t.Subject] = d
	if r.deletionHistory == nil {
		r.deletionHistory = make(map[string]DeletionRequest)
	}
	r.deletionHistory[d.ID] = d
	r.appendAudit(AuditEvent{ID: d.ID, Type: "ACCOUNT_DELETION_CANCELLED", IdentityID: t.Subject, SessionID: t.Session, Outcome: "CANCELLED", OccurredAt: now, SecurityEvent: true})
	return d, nil
}
