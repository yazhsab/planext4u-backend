package social

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"time"

	"github.com/jackc/pgx/v5"
)

type telemetryQuery interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func rewardFeatureInstalled(ctx context.Context, q telemetryQuery) (bool, error) {
	var yes bool
	e := q.QueryRow(ctx, `SELECT to_regclass('social.verified_interaction_events') IS NOT NULL AND to_regclass('configuration.social_reward_policy_heads') IS NOT NULL`).Scan(&yes)
	return yes, e
}
func telemetryLocks(ctx context.Context, tx pgx.Tx, tenant, country string, write bool) error {
	for _, key := range []string{"commercialgeo:" + tenant, "telemetry:" + tenant} {
		if _, e := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1,0))`, key); e != nil {
			return e
		}
	}
	sql := `SELECT pg_advisory_xact_lock_shared(hashtextextended($1,0))`
	if write {
		sql = `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`
	}
	_, e := tx.Exec(ctx, sql, "social-audience:"+tenant+":"+country)
	return e
}
func telemetryPrivate(ctx context.Context, q telemetryQuery, tenant, country, subject string, now time.Time, analytics bool) (int64, error) {
	var allowed bool
	var version int64
	e := q.QueryRow(ctx, `SELECT i.active AND(NOT $5 OR i.analytics_allowed)AND i.deletion_status<>'COMPLETED' AND(i.deletion_effective_at IS NULL OR i.deletion_effective_at>$4)AND identity.participant_is_operational($1,$2,$3),i.analytics_consent_version FROM identity.telemetry_subject_authority i WHERE i.tenant_id=$1 AND i.identity_id=$3`, tenant, country, subject, now, analytics).Scan(&allowed, &version)
	if e == pgx.ErrNoRows {
		return 0, ErrForbidden
	}
	if e != nil {
		return 0, e
	}
	if !allowed {
		return 0, ErrForbidden
	}
	return version, nil
}
func verifiedTelemetryDevice(ctx context.Context, q telemetryQuery, a Actor, now time.Time) (bool, error) {
	if a.DeviceReference == "" || len(a.DeviceReference) > 128 || !safeID(a.DeviceReference) {
		return false, nil
	}
	var yes bool
	e := q.QueryRow(ctx, `SELECT identity.telemetry_device_is_current($1,$2,$3,$4,$5)`, a.TenantID, a.Country, a.Subject, a.DeviceReference, now).Scan(&yes)
	return yes, e
}
func deviceFingerprint(device string) string {
	sum := sha256.Sum256([]byte(device))
	return hex.EncodeToString(sum[:])
}
func loadRewardPolicy(ctx context.Context, q telemetryQuery, tenant, country string) (CreatorRewardPolicy, time.Time, error) {
	var p CreatorRewardPolicy
	var raw []byte
	var at time.Time
	var id string
	var revision int64
	e := q.QueryRow(ctx, `SELECT p.id::text,p.revision,p.snapshot,p.created_at FROM configuration.social_reward_policy_heads h JOIN configuration.social_reward_policies p ON p.id=h.policy_id AND p.revision=h.revision AND p.tenant_id=h.tenant_id AND p.country=h.country WHERE h.tenant_id=$1 AND h.country=$2`, tenant, country).Scan(&id, &revision, &raw, &at)
	if e == pgx.ErrNoRows {
		return p, at, ErrRewardsUnavailable
	}
	if e != nil {
		return p, at, e
	}
	if !decodeRewardJSON(raw, &p) || !rewardPolicyValid(p) || p.ID != id || p.Revision != revision || at.IsZero() {
		return p, at, ErrConflict
	}
	return p, at, nil
}

type telemetrySource struct{ Kind, ID, Creator, Fingerprint string }

func (s *PostgresService) telemetrySource(ctx context.Context, tx pgx.Tx, a Actor, kind, id string) (telemetrySource, error) {
	out := telemetrySource{Kind: kind, ID: id}
	if !rewardUUID(id) || (kind != ContentPost && kind != ContentReel && kind != ContentStory && kind != ContentCreator) {
		return out, ErrInvalidRequest
	}
	switch kind {
	case ContentPost:
		p, e := s.loadSocialPost(ctx, tx, a, id)
		if e == pgx.ErrNoRows {
			return out, ErrNotFound
		}
		if e != nil {
			return out, e
		}
		if p.Status != PostPublished {
			return out, ErrNotFound
		}
		out.Creator = p.Author.ID

	case ContentReel, ContentStory:
		e, e2 := s.loadSocialEphemeral(ctx, tx, a, id)
		if e2 == pgx.ErrNoRows {
			return out, ErrNotFound
		}
		if e2 != nil {
			return out, e2
		}
		if e.Kind != kind || e.Status != "PUBLISHED" {
			return out, ErrNotFound
		}
		out.Creator = e.Author.ID

	case ContentCreator:
		p, e := s.loadSocialProfile(ctx, tx, a, id)
		if e == pgx.ErrNoRows {
			return out, ErrNotFound
		}
		if e != nil {
			return out, e
		}
		if p.Relationship == "BLOCKED" {
			return out, ErrNotFound
		}
		out.Creator = p.ID
	}
	var visible bool
	if e := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM social.profiles p WHERE p.identity_id=$3 AND p.tenant_id=$1 AND p.country=$2 AND(p.identity_id=$4 OR NOT p.private OR EXISTS(SELECT 1 FROM social.follows f WHERE f.tenant_id=p.tenant_id AND f.country=p.country AND f.following_identity_id=p.identity_id AND f.follower_identity_id=$4 AND f.status='ACCEPTED'))AND NOT EXISTS(SELECT 1 FROM social.relationship_controls r WHERE r.tenant_id=p.tenant_id AND r.country=p.country AND((r.control='BLOCK' AND((r.actor_identity_id=$4 AND r.target_identity_id=p.identity_id)OR(r.actor_identity_id=p.identity_id AND r.target_identity_id=$4)))OR(r.control='MUTE' AND r.actor_identity_id=$4 AND r.target_identity_id=p.identity_id))))`, a.TenantID, a.Country, out.Creator, a.Subject).Scan(&visible); e != nil {
		return out, e
	}
	if !visible {
		return out, ErrNotFound
	}
	var current bool
	if e := tx.QueryRow(ctx, `SELECT social.creator_reward_source_current($1,$2,$3,$4,$5,$6)`, a.TenantID, a.Country, out.Creator, kind, id, s.Now()).Scan(&current); e != nil {
		return out, e
	}
	if !current {
		return out, ErrNotFound
	}
	if err := tx.QueryRow(ctx, `SELECT social.creator_source_fingerprint($1,$2,$3,$4,$5)`, a.TenantID, a.Country, out.Creator, kind, id).Scan(&out.Fingerprint); err != nil {
		return out, err
	}
	return out, nil
}
