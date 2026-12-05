package localverticals

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// Reuse the existing identity-owned minimal Boolean. It contains no contact,
// deletion reason or session data; local verticals has no raw identity grant.
func (s *PostgresService) EnableHomeOwnerPrivacy(ctx context.Context) error {
	if err := s.homeOwnerPrivacySourceReady(ctx); err != nil {
		return err
	}
	s.homeOwnerPrivacy.Store(true)
	return nil
}
func (s *PostgresService) homeOwnerPrivacySourceReady(ctx context.Context) error {
	var allowed bool
	if err := s.pool.QueryRow(ctx, `SELECT identity.classified_subject_is_active($1,$2,$3)`, "00000000-0000-4000-8000-000000000000", "IN", "00000000-0000-4000-8000-000000000000").Scan(&allowed); err != nil {
		return fmt.Errorf("home owner privacy authority unavailable: %w", err)
	}
	return nil
}
func (s *PostgresService) guardHomeOwner(ctx context.Context, q localQuerier, tenant, country, subject string) error {
	if !s.homeOwnerPrivacy.Load() {
		return nil
	}
	return classifiedSubjectCurrent(ctx, q, tenant, country, subject)
}
func (s *PostgresService) homePublicOwnerClause() string {
	if !s.homeOwnerPrivacy.Load() {
		return ""
	}
	return ` AND identity.classified_subject_is_active(home_listings.tenant_id::text,home_listings.country::text,home_listings.owner_identity_id::text) `
}
func (s *PostgresService) homeCommandOptions() pgx.TxOptions {
	if s.homeOwnerPrivacy.Load() {
		return pgx.TxOptions{IsoLevel: pgx.ReadCommitted}
	}
	return pgx.TxOptions{IsoLevel: pgx.Serializable}
}
func (s *PostgresService) guardHomeInteraction(ctx context.Context, tx pgx.Tx, actor Actor, id string) error {
	if !s.homeOwnerPrivacy.Load() {
		return nil
	}
	// Lock before command/listing rows; after waits the read-committed query sees
	// the current owner, account state and database-clock deadline.
	if err := classifiedSourceLocks(ctx, tx, actor.TenantID); err != nil {
		return err
	}
	if err := s.guardHomeOwner(ctx, tx, actor.TenantID, actor.Country, actor.Subject); err != nil {
		return err
	}
	var owner string
	if err := tx.QueryRow(ctx, `SELECT owner_identity_id::text FROM local_verticals.home_listings WHERE id=$1 AND tenant_id=$2 AND country=$3`, id, actor.TenantID, actor.Country).Scan(&owner); err != nil {
		if err == pgx.ErrNoRows {
			return ErrNotFound
		}
		return err
	}
	return s.guardHomeOwner(ctx, tx, actor.TenantID, actor.Country, owner)
}
