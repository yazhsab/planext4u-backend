package social

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
)

type recipientFeatureFlag struct{ atomic.Bool }

type recipientQuerier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

// EnableRecipientDiscovery is a trusted startup operation for a paired rollout.
// A missing identity authority cannot enable an unguarded directory or new DM path.
func (s *PostgresService) EnableRecipientDiscovery(ctx context.Context) error {
	if ctx == nil {
		return ErrInvalidRequest
	}
	if err := s.recipientSourceReady(ctx); err != nil {
		return err
	}
	s.recipientDiscovery.Store(true)
	return nil
}
func (s *PostgresService) recipientSourceReady(ctx context.Context) error {
	var ready bool
	err := s.pool.QueryRow(ctx, `SELECT COALESCE(has_function_privilege(to_regprocedure('identity.social_messaging_allowed(text,text,text)'),'EXECUTE'),false)
 AND to_regclass('social.recipient_handle_prefix_idx') IS NOT NULL
 AND to_regclass('social.recipient_name_prefix_idx') IS NOT NULL`).Scan(&ready)
	if err != nil {
		return errors.Join(ErrRecipientDiscoveryUnavailable, err)
	}
	if !ready {
		return ErrRecipientDiscoveryUnavailable
	}
	return nil
}
func recipientContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 3*time.Second)
}
func checkRecipientIdentity(ctx context.Context, q recipientQuerier, actor Actor, id string) (bool, error) {
	var active bool
	err := q.QueryRow(ctx, `SELECT identity.social_messaging_allowed($1::text,$2::text,$3::text)
 AND NOT EXISTS(SELECT 1 FROM social.profiles own WHERE own.identity_id=$3::uuid AND (own.tenant_id<>$1::uuid OR own.country<>$2))`, actor.TenantID, actor.Country, id).Scan(&active)
	if err != nil {
		return false, errors.Join(ErrRecipientDiscoveryUnavailable, err)
	}
	return active, nil
}

const recipientSelect = `SELECT p.identity_id::text,p.handle,p.display_name,p.private,p.verified,
 COALESCE(f.status,'NONE'),COALESCE(f.status='ACCEPTED',false) AND EXISTS(
  SELECT 1 FROM social.follows reverse_follow WHERE reverse_follow.tenant_id=p.tenant_id AND reverse_follow.country=p.country
  AND reverse_follow.follower_identity_id=p.identity_id AND reverse_follow.following_identity_id=$3 AND reverse_follow.status='ACCEPTED'),
 EXISTS(SELECT 1 FROM social.relationship_controls m WHERE m.tenant_id=p.tenant_id AND m.country=p.country
  AND m.actor_identity_id=$3 AND m.target_identity_id=p.identity_id AND m.control='MUTE'),
 COALESCE(c.id::text,''),COALESCE(c.status,''),COALESCE(c.requested_by_identity_id::text,'')
 FROM social.profiles p
 LEFT JOIN social.follows f ON f.tenant_id=p.tenant_id AND f.country=p.country AND f.follower_identity_id=$3 AND f.following_identity_id=p.identity_id
 LEFT JOIN LATERAL(SELECT candidate.id,candidate.status,candidate.requested_by_identity_id
  FROM social.conversations candidate WHERE candidate.tenant_id=p.tenant_id AND candidate.country=p.country
  AND cardinality(candidate.participant_ids)=2 AND candidate.participant_ids @> ARRAY[$3::uuid,p.identity_id]
  ORDER BY candidate.id LIMIT 1)c ON true
 WHERE p.tenant_id=$1 AND p.country=$2 AND p.identity_id<>$3
 AND identity.social_messaging_allowed($1::text,$2::text,$3::text)
 AND NOT EXISTS(SELECT 1 FROM social.profiles own WHERE own.identity_id=$3 AND (own.tenant_id<>$1 OR own.country<>$2))
 AND identity.social_messaging_allowed($1::text,$2::text,p.identity_id::text)
 AND NOT EXISTS(SELECT 1 FROM social.relationship_controls b WHERE b.tenant_id=p.tenant_id AND b.country=p.country
  AND b.control='BLOCK' AND ((b.actor_identity_id=$3 AND b.target_identity_id=p.identity_id) OR (b.actor_identity_id=p.identity_id AND b.target_identity_id=$3)))
 AND (NOT p.private OR f.status='ACCEPTED' OR c.status='ACCEPTED' OR (c.status='REQUESTED' AND c.requested_by_identity_id=p.identity_id))`

func scanRecipient(row interface{ Scan(...any) error }, actor Actor) (RecipientEntry, error) {
	var f recipientFacts
	f.Profile.tenantID, f.Profile.country = actor.TenantID, actor.Country
	if err := row.Scan(&f.Profile.ID, &f.Profile.Handle, &f.Profile.DisplayName, &f.Profile.Private, &f.Profile.Verified,
		&f.FollowStatus, &f.Mutual, &f.Muted, &f.ConversationID, &f.ConversationStatus, &f.RequestedBy); err != nil {
		return RecipientEntry{}, err
	}
	if f.ConversationID != "" && (f.RequestedBy != actor.Subject && f.RequestedBy != f.Profile.ID) {
		return RecipientEntry{}, ErrRecipientDiscoveryUnavailable
	}
	entry, visible := decideRecipient(actor, f)
	if !visible {
		return RecipientEntry{}, ErrRecipientDiscoveryUnavailable
	}
	return entry, nil
}
func (s *PostgresService) SearchRecipients(actor Actor, r RecipientSearchRequest) (RecipientPage, error) {
	if !postgresSocialActor(actor) || !validCustomer(actor) {
		return RecipientPage{}, ErrForbidden
	}
	q, err := normalizeRecipientQuery(actor, r)
	if err != nil {
		return RecipientPage{}, err
	}
	if !s.recipientDiscovery.Load() {
		return RecipientPage{}, ErrRecipientDiscoveryUnavailable
	}
	if q.AfterID != "" && !socialUUID(q.AfterID) {
		return RecipientPage{}, ErrInvalidRequest
	}
	ctx, cancel := recipientContext()
	defer cancel()
	active, err := checkRecipientIdentity(ctx, s.pool, actor, actor.Subject)
	if err != nil {
		return RecipientPage{}, err
	}
	if !active {
		return RecipientPage{}, ErrForbidden
	}
	afterID := q.AfterID
	if afterID == "" {
		afterID = "00000000-0000-0000-0000-000000000000"
	}
	predicate := ` AND (lower(p.handle) COLLATE "C" LIKE $4 ESCAPE E'\\' OR social.recipient_lookup_key(p.display_name) LIKE $4 ESCAPE E'\\')`
	if q.HandleOnly {
		predicate = ` AND lower(p.handle) COLLATE "C" LIKE $4 ESCAPE E'\\'`
	}
	rows, err := s.pool.Query(ctx, recipientSelect+predicate+` AND ($5='' OR (lower(p.handle) COLLATE "C",p.identity_id)>($5 COLLATE "C",$6::uuid)) ORDER BY lower(p.handle) COLLATE "C",p.identity_id LIMIT $7`,
		actor.TenantID, actor.Country, actor.Subject, escapedRecipientPrefix(q.Text), q.AfterHandle, afterID, q.Limit+1)
	if err != nil {
		return RecipientPage{}, errors.Join(ErrRecipientDiscoveryUnavailable, err)
	}
	defer rows.Close()
	items := []RecipientEntry{}
	for rows.Next() {
		entry, e := scanRecipient(rows, actor)
		if e != nil {
			return RecipientPage{}, errors.Join(ErrRecipientDiscoveryUnavailable, e)
		}
		items = append(items, entry)
	}
	if err = rows.Err(); err != nil {
		return RecipientPage{}, errors.Join(ErrRecipientDiscoveryUnavailable, err)
	}
	page := RecipientPage{Items: items}
	if len(items) > q.Limit {
		page.Items = items[:q.Limit]
		page.NextCursor = recipientNext(q, page.Items[q.Limit-1])
	}
	return page, nil
}
func (s *PostgresService) MessagingEntry(actor Actor, id string) (RecipientEntry, error) {
	if !postgresSocialActor(actor) || !validCustomer(actor) {
		return RecipientEntry{}, ErrForbidden
	}
	if !socialUUID(id) || id == actor.Subject {
		return RecipientEntry{}, ErrNotFound
	}
	if !s.recipientDiscovery.Load() {
		return RecipientEntry{}, ErrRecipientDiscoveryUnavailable
	}
	ctx, cancel := recipientContext()
	defer cancel()
	active, err := checkRecipientIdentity(ctx, s.pool, actor, actor.Subject)
	if err != nil {
		return RecipientEntry{}, err
	}
	if !active {
		return RecipientEntry{}, ErrForbidden
	}
	entry, err := scanRecipient(s.pool.QueryRow(ctx, recipientSelect+` AND p.identity_id=$4`, actor.TenantID, actor.Country, actor.Subject, id), actor)
	if errors.Is(err, pgx.ErrNoRows) {
		return RecipientEntry{}, ErrNotFound
	}
	if err != nil {
		return RecipientEntry{}, errors.Join(ErrRecipientDiscoveryUnavailable, err)
	}
	return entry, nil
}

func (s *PostgresService) recipientScopeLock(ctx context.Context, tx pgx.Tx, actor Actor) error {
	if !s.recipientDiscovery.Load() {
		return nil
	}
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1,0))`, "commercialgeo:"+actor.TenantID)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrRecipientDiscoveryUnavailable, err)
	}
	return nil
}
func (s *PostgresService) guardRecipientOpen(ctx context.Context, tx pgx.Tx, actor Actor, id string) error {
	if !s.recipientDiscovery.Load() {
		return nil
	}
	active, err := checkRecipientIdentity(ctx, tx, actor, actor.Subject)
	if err != nil {
		return err
	}
	if !active {
		return ErrForbidden
	}
	if err = socialPairLock(ctx, tx, actor, id); err != nil {
		return err
	}
	// Serialize current owner privacy with this request; a search result is not
	// permission to open a conversation after a private-audience change.
	var target string
	if err = tx.QueryRow(ctx, `SELECT identity_id::text FROM social.profiles WHERE tenant_id=$1 AND country=$2 AND identity_id=$3 FOR SHARE`, actor.TenantID, actor.Country, id).Scan(&target); errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	_, err = scanRecipient(tx.QueryRow(ctx, recipientSelect+` AND p.identity_id=$4`, actor.TenantID, actor.Country, actor.Subject, id), actor)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return errors.Join(ErrRecipientDiscoveryUnavailable, err)
	}
	return nil
}

func (s *PostgresService) guardRecipientActorProfile(ctx context.Context, tx pgx.Tx, actor Actor) error {
	if !s.recipientDiscovery.Load() {
		return nil
	}
	var valid bool
	if err := tx.QueryRow(ctx, `SELECT tenant_id=$1 AND country=$2 FROM social.profiles WHERE identity_id=$3 FOR SHARE`, actor.TenantID, actor.Country, actor.Subject).Scan(&valid); err != nil {
		return err
	}
	if !valid {
		return ErrForbidden
	}
	return nil
}

func (s *PostgresService) guardRecipientConversation(ctx context.Context, tx pgx.Tx, actor Actor, id string) error {
	if !s.recipientDiscovery.Load() {
		return nil
	}
	c, err := loadSocialConversation(ctx, tx, actor, id, false)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if len(c.ParticipantIDs) != 2 {
		return ErrNotFound
	}
	return s.guardRecipientOpen(ctx, tx, actor, otherParticipant(actor.Subject, c.ParticipantIDs))
}
