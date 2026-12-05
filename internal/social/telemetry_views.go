package social

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func (s *PostgresService) StartQualifiedView(ctx context.Context, a Actor, key, kind, id string) (QualifiedViewSession, bool, error) {
	var out QualifiedViewSession
	if !validKey(key) || kind == ContentCreator {
		return out, false, ErrInvalidRequest
	}
	tx, e := s.telemetryBegin(ctx, a)
	if e != nil {
		return out, false, e
	}
	defer tx.Rollback(ctx)
	if e = socialCommandLock(ctx, tx, a, "qualified-view", key); e != nil {
		return out, false, e
	}
	fp := digest([]string{kind, id, a.SessionID, deviceFingerprint(a.DeviceReference)})
	if found, e := s.loadSocialReplay(ctx, tx, a, "qualified-view", key, fp, &out); e != nil {
		return out, false, e
	} else if found {
		// Replays do not issue a new token or extend the original expiry.
		now, e := telemetryNow(ctx, tx, s.Now())
		if e != nil {
			return out, false, e
		}
		if _, e = telemetryActor(ctx, tx, a, now); e != nil {
			return out, false, e
		}
		return out, true, nil
	}
	now, e := telemetryNow(ctx, tx, s.Now())
	if e != nil {
		return out, false, e
	}
	version, e := telemetryActor(ctx, tx, a, now)
	if e != nil {
		return out, false, e
	}
	policy, _, e := loadRewardPolicy(ctx, tx, a.TenantID, a.Country)
	if e != nil {
		return out, false, e
	}
	if !policy.Enabled {
		return out, false, ErrRewardsUnavailable
	}
	source, e := s.telemetrySource(ctx, tx, a, kind, id)
	if e != nil {
		return out, false, e
	}
	if source.Creator == a.Subject {
		return out, false, ErrForbidden
	}
	if _, e = telemetryPrivate(ctx, tx, a.TenantID, a.Country, source.Creator, now, true); e != nil {
		return out, false, e
	}
	// Serial audience lock and hard bounds prevent unbounded parallel session creation.
	if _, e = tx.Exec(ctx, `UPDATE social.qualified_view_sessions SET state='EXPIRED' WHERE tenant_id=$1 AND country=$2 AND actor_id=$3 AND state='OPEN' AND expires_at<=$4`, a.TenantID, a.Country, a.Subject, now); e != nil {
		return out, false, e
	}
	var count int64
	if e = tx.QueryRow(ctx, `SELECT count(*) FROM social.qualified_view_sessions WHERE tenant_id=$1 AND country=$2 AND (actor_id=$3 OR device_hash=$4) AND created_at>=$5`, a.TenantID, a.Country, a.Subject, deviceFingerprint(a.DeviceReference), now.Add(-24*time.Hour)).Scan(&count); e != nil {
		return out, false, e
	}
	if count >= 100 {
		return out, false, ErrConflict
	}
	video, duration, e := viewMedia(ctx, tx, a, source)
	if e != nil {
		return out, false, e
	}
	if video && duration < policy.MinimumViewSeconds*1000 {
		return out, false, ErrForbidden
	}
	out = QualifiedViewSession{ID: uuid.NewString(), SourceKind: kind, SourceID: id, QualifyAfter: now.Add(time.Duration(policy.MinimumViewSeconds) * time.Second), ExpiresAt: now.Add(time.Duration(policy.ViewSessionTTLSeconds) * time.Second)}
	if out.Token, e = s.viewToken(a, out.ID, 0); e != nil {
		return out, false, e
	}
	// A fresh, fully authorized foreground source supersedes abandoned OPEN
	// evidence on this actor/device. Qualified proofs and exact-key receipts stay
	// immutable, and no abandoned interval transfers to the new session.
	if _, e = tx.Exec(ctx, `UPDATE social.qualified_view_sessions SET state='INELIGIBLE' WHERE tenant_id=$1 AND country=$2 AND(actor_id=$3 OR device_hash=$4)AND state='OPEN'`, a.TenantID, a.Country, a.Subject, deviceFingerprint(a.DeviceReference)); e != nil {
		return out, false, e
	}
	_, e = tx.Exec(ctx, `INSERT INTO social.qualified_view_sessions(id,tenant_id,country,actor_id,device_hash,session_id,source_kind,source_id,creator_id,policy_id,policy_revision,source_fingerprint,consent_version,qualify_after,expires_at,created_at,video,duration_ms,last_pulse_at,retain_until)VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$16,$19)`, out.ID, a.TenantID, a.Country, a.Subject, deviceFingerprint(a.DeviceReference), a.SessionID, kind, id, source.Creator, policy.ID, policy.Revision, source.Fingerprint, version, out.QualifyAfter, out.ExpiresAt, now, video, duration, now.Add(time.Duration(policy.TelemetryRetentionDays)*24*time.Hour))
	if e != nil {
		return out, false, mapSocialError(e)
	}
	if e = storeSocialReplay(ctx, tx, a, "qualified-view", key, fp, out, now); e != nil {
		return out, false, e
	}
	return out, false, tx.Commit(ctx)
}
func viewMedia(ctx context.Context, tx pgx.Tx, a Actor, source telemetrySource) (bool, int64, error) {
	var video bool
	var duration int64
	e := tx.QueryRow(ctx, `SELECT COALESCE(bool_or(m.purpose='SOCIAL_VIDEO'),false),COALESCE(max(m.duration_ms),0) FROM media.sealed_social_asset_authority m WHERE m.tenant_id=$1 AND m.country=$2 AND m.owner_id=$3 AND(m.id IN(SELECT unnest(p.media_asset_ids)FROM social.posts p WHERE p.id=$4 AND $5='POST')OR m.id IN(SELECT j.media_asset_id FROM social.ephemeral_content e JOIN social.media_jobs j ON j.id=e.media_job_id WHERE e.id=$4 AND $5 IN('REEL','STORY')))`, a.TenantID, a.Country, source.Creator, source.ID, source.Kind).Scan(&video, &duration)
	return video, duration, e
}

type ViewPulseResult struct {
	Qualified bool                 `json:"qualified"`
	Replayed  bool                 `json:"replayed"`
	Session   QualifiedViewSession `json:"session"`
}

func (s *PostgresService) PulseQualifiedView(ctx context.Context, a Actor, key, id string, in ViewPulse) (ViewPulseResult, error) {
	var out ViewPulseResult
	if !validKey(key) || !rewardUUID(id) || in.Sequence < 1 || in.PositionMS < 0 || len(in.Token) > 4096 {
		return out, ErrInvalidRequest
	}
	tx, e := s.telemetryBegin(ctx, a)
	if e != nil {
		return out, e
	}
	defer tx.Rollback(ctx)
	if e = socialCommandLock(ctx, tx, a, "view-pulse:"+id, key); e != nil {
		return out, e
	}
	fp := digest(in)
	if found, e := s.loadSocialReplay(ctx, tx, a, "view-pulse:"+id, key, fp, &out); e != nil {
		return out, e
	} else if found {
		out.Replayed = true
		return out, nil
	}
	var creator, kind, sourceID, sourceFP, state, session string
	var device string
	var consent, sequence, contiguous, position, duration int64
	var video, wasForeground, wasPlaying bool
	var last, created, expiry, qualify time.Time
	e = tx.QueryRow(ctx, `SELECT creator_id::text,source_kind,source_id::text,source_fingerprint,state,session_id,device_hash,consent_version,sequence,contiguous_ms,last_position_ms,video,duration_ms,last_foreground,last_playing,last_pulse_at,created_at,expires_at,qualify_after FROM social.qualified_view_sessions WHERE id=$1 AND tenant_id=$2 AND country=$3 AND actor_id=$4 FOR UPDATE`, id, a.TenantID, a.Country, a.Subject).Scan(&creator, &kind, &sourceID, &sourceFP, &state, &session, &device, &consent, &sequence, &contiguous, &position, &video, &duration, &wasForeground, &wasPlaying, &last, &created, &expiry, &qualify)
	if errors.Is(e, pgx.ErrNoRows) {
		return out, ErrNotFound
	}
	if e != nil {
		return out, e
	}
	if session != a.SessionID || device != deviceFingerprint(a.DeviceReference) || in.Sequence != sequence+1 || !s.checkViewToken(a, id, sequence, in.Token) {
		return out, ErrConflict
	}
	now, e := telemetryNow(ctx, tx, s.Now())
	if e != nil {
		return out, e
	}
	version, e := telemetryActor(ctx, tx, a, now)
	if e != nil {
		return out, e
	}
	if state != "OPEN" || !now.Before(expiry) || version != consent {
		return out, ErrConflict
	}
	policy, _, e := loadRewardPolicy(ctx, tx, a.TenantID, a.Country)
	if e != nil {
		return out, e
	}
	if !policy.Enabled {
		return out, ErrRewardsUnavailable
	}
	source, e := s.telemetrySource(ctx, tx, a, kind, sourceID)
	if e != nil {
		return out, e
	}
	if source.Creator != creator || source.Fingerprint != sourceFP {
		return out, ErrConflict
	}
	if _, e = telemetryPrivate(ctx, tx, a.TenantID, a.Country, creator, now, true); e != nil {
		return out, e
	}
	elapsed := now.Sub(last).Milliseconds()
	if sequence > 0 && elapsed < 20 {
		return out, ErrConflict
	}
	valid := wasForeground && in.Foreground && elapsed <= 5000
	if video {
		delta := in.PositionMS - position
		valid = valid && wasPlaying && in.Playing && in.PositionMS <= duration && delta >= 0 && delta <= elapsed+250
		if delta < elapsed {
			elapsed = delta
		}
	}
	if valid {
		contiguous += elapsed
	} else {
		contiguous = 0
	}
	minimum := qualify.Sub(created).Milliseconds()
	out.Qualified = contiguous >= minimum
	state = "OPEN"
	if out.Qualified {
		state = "QUALIFIED"
	}
	_, e = tx.Exec(ctx, `UPDATE social.qualified_view_sessions SET sequence=$2,contiguous_ms=$3,last_pulse_at=$4::timestamptz,last_position_ms=$5,state=$6,last_foreground=$7,last_playing=$8,completed_at=CASE WHEN $6='QUALIFIED' THEN $4::timestamptz ELSE NULL END WHERE id=$1`, id, in.Sequence, contiguous, now, in.PositionMS, state, in.Foreground, in.Playing)
	if e != nil {
		return out, e
	}
	if out.Qualified {
		if e = s.recordVerifiedTelemetry(ctx, tx, a, source, MetricView, id, consent, now, policy); e != nil {
			return out, e
		}
	}
	out.Session = QualifiedViewSession{ID: id, SourceKind: kind, SourceID: sourceID, Sequence: in.Sequence, QualifyAfter: now.Add(time.Duration(max(int64(0), minimum-contiguous)) * time.Millisecond), ExpiresAt: expiry}
	if out.Session.Token, e = s.viewToken(a, id, in.Sequence); e != nil {
		return out, e
	}
	if e = storeSocialReplay(ctx, tx, a, "view-pulse:"+id, key, fp, out, now); e != nil {
		return out, e
	}
	return out, tx.Commit(ctx)
}
