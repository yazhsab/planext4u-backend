package social

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Called only in the canonical source mutation transaction. Missing consent or
// configuration never invents a device and never blocks an ordinary interaction.
func (s *PostgresService) recordCanonicalTelemetry(ctx context.Context, tx pgx.Tx, a Actor, kind, id, metric, reference string) error {
	if !s.creatorRewards.Load() {
		return nil
	}
	now, e := telemetryNow(ctx, tx, s.Now())
	if e != nil {
		return e
	}
	version, e := telemetryActor(ctx, tx, a, now)
	if telemetryOptionalError(e) {
		return nil
	}
	if e != nil {
		return e
	}
	p, _, e := loadRewardPolicy(ctx, tx, a.TenantID, a.Country)
	if errors.Is(e, ErrRewardsUnavailable) {
		return nil
	}
	if e != nil {
		return e
	}
	if !p.Enabled || metric == MetricSubscriber && p.SubscriberConversion != "ACCEPTED_FOLLOW" {
		return nil
	}
	source, e := s.telemetrySource(ctx, tx, a, kind, id)
	if telemetryOptionalError(e) {
		return nil
	}
	if e != nil {
		return e
	}
	if source.Creator == a.Subject {
		return nil
	}
	if _, e = telemetryPrivate(ctx, tx, a.TenantID, a.Country, source.Creator, now, true); telemetryOptionalError(e) {
		return nil
	} else if e != nil {
		return e
	}
	return s.recordVerifiedTelemetry(ctx, tx, a, source, metric, reference, version, now, p)
}
func (s *PostgresService) recordVerifiedTelemetry(ctx context.Context, tx pgx.Tx, a Actor, source telemetrySource, metric, reference string, consent int64, now time.Time, p CreatorRewardPolicy) error {
	if a.Subject == source.Creator {
		return ErrForbidden
	}
	tag, e := tx.Exec(ctx, `INSERT INTO social.verified_interaction_events(id,tenant_id,country,actor_id,device_hash,session_id,consent_version,creator_id,source_fingerprint,source_kind,source_id,metric,source_reference,created_at,retain_until,policy_id,policy_revision)VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,NULLIF($13,'')::uuid,$14,$15,$16,$17)ON CONFLICT DO NOTHING`, uuid.NewString(), a.TenantID, a.Country, a.Subject, deviceFingerprint(a.DeviceReference), a.SessionID, consent, source.Creator, source.Fingerprint, source.Kind, source.ID, metric, reference, now, now.Add(time.Duration(p.TelemetryRetentionDays)*24*time.Hour), p.ID, p.Revision)
	if e != nil {
		return e
	}
	if tag.RowsAffected() == 0 {
		return nil
	}
	return s.createThresholdClaims(ctx, tx, a, source, metric, now, p)
}
func (s *PostgresService) bindFollowRequester(ctx context.Context, tx pgx.Tx, a Actor, followID string) error {
	if !s.creatorRewards.Load() {
		return nil
	}
	now, e := telemetryNow(ctx, tx, s.Now())
	if e != nil {
		return e
	}
	_, e = telemetryActor(ctx, tx, a, now)
	if telemetryOptionalError(e) {
		return nil
	}
	if e != nil {
		return e
	}
	policy, _, e := loadRewardPolicy(ctx, tx, a.TenantID, a.Country)
	if errors.Is(e, ErrRewardsUnavailable) {
		return nil
	}
	if e != nil {
		return e
	}
	if !policy.Enabled || policy.SubscriberConversion != "ACCEPTED_FOLLOW" {
		return nil
	}
	key, cipher, e := s.creatorDeviceCipher.seal(a.TenantID, a.Country, a.Subject, "follow:"+followID, a.DeviceReference, 1)
	if e != nil {
		return e
	}
	_, e = tx.Exec(ctx, `UPDATE social.follows SET requester_device_hash=$2,requester_device_ciphertext=$3,requester_device_key_id=$4,requester_session_id=$5,requester_device_retain_until=$6,requester_device_verified=true WHERE id=$1`, followID, deviceFingerprint(a.DeviceReference), cipher, key, a.SessionID, now.Add(time.Duration(policy.TelemetryRetentionDays)*24*time.Hour))
	return e
}
func (s *PostgresService) recordAcceptedFollow(ctx context.Context, tx pgx.Tx, creator Actor, follow Follow) error {
	if !s.creatorRewards.Load() {
		return nil
	}
	a := creator
	a.Subject = follow.FollowerID
	var valid bool
	var hash string
	var key *string
	var ciphertext []byte
	var retain *time.Time
	e := tx.QueryRow(ctx, `SELECT COALESCE(requester_device_hash,''),requester_session_id,requester_device_verified,requester_device_key_id,requester_device_ciphertext,requester_device_retain_until FROM social.follows WHERE id=$1 AND tenant_id=$2 AND country=$3 AND status='ACCEPTED'`, follow.ID, creator.TenantID, creator.Country).Scan(&hash, &a.SessionID, &valid, &key, &ciphertext, &retain)
	if e != nil {
		return e
	}
	if !valid || key == nil || retain == nil || !s.Now().Before(*retain) {
		return nil
	}
	a.DeviceReference, e = s.creatorDeviceCipher.open(*key, a.TenantID, a.Country, a.Subject, "follow:"+follow.ID, 1, ciphertext)
	if errors.Is(e, ErrRewardsUnavailable) {
		return nil
	}
	if e != nil {
		return e
	}
	if deviceFingerprint(a.DeviceReference) != hash {
		return ErrConflict
	}
	return s.recordCanonicalTelemetry(ctx, tx, a, ContentCreator, follow.FollowingID, MetricSubscriber, follow.ID)
}
