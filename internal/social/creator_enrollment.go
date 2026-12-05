package social

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func creatorEnrollment(ctx context.Context, q telemetryQuery, a Actor) (CreatorEnrollment, error) {
	var out CreatorEnrollment
	e := q.QueryRow(ctx, `SELECT revision,enrolled,updated_at FROM social.creator_reward_accounts WHERE tenant_id=$1 AND country=$2 AND creator_id=$3`, a.TenantID, a.Country, a.Subject).Scan(&out.Revision, &out.Enrolled, &out.UpdatedAt)
	if errors.Is(e, pgx.ErrNoRows) {
		e = nil
	}
	return out, e
}
func (s *PostgresService) CreatorEligibility(ctx context.Context, a Actor) (CreatorEligibility, error) {
	out := CreatorEligibility{Reason: "PROGRAM_UNAVAILABLE"}
	if !s.creatorRewards.Load() {
		return out, nil
	}
	tx, e := s.telemetryBegin(ctx, a)
	if e != nil {
		return out, e
	}
	defer tx.Rollback(ctx)
	now, e := telemetryNow(ctx, tx, s.Now())
	if e != nil {
		return out, e
	}
	if e = telemetrySessionWithoutAnalytics(ctx, tx, a, now); e != nil {
		return out, e
	}
	finish := func() (CreatorEligibility, error) {
		observed, err := telemetryNow(ctx, tx, s.Now())
		if err != nil {
			return CreatorEligibility{}, err
		}
		out.SnapshotAt = &observed
		return out, nil
	}
	if out.Enrollment, e = creatorEnrollment(ctx, tx, a); e != nil {
		return out, e
	}
	policy, publishedAt, e := loadRewardPolicy(ctx, tx, a.TenantID, a.Country)
	if errors.Is(e, ErrRewardsUnavailable) {
		return finish()
	}
	if e != nil {
		return out, e
	}
	out.Available = policy.Enabled
	if !policy.Enabled {
		out.Reason = "PROGRAM_DISABLED"
		return finish()
	}
	if s.creatorDeviceCipher == nil || s.creatorDeviceCipher.keys[s.creatorDeviceCipher.current] == nil {
		out.Available = false
		return finish()
	}
	out.Program = &CreatorProgramTerms{
		ID: policy.ID, Revision: policy.Revision, PublishedAt: publishedAt.UTC(),
		MinimumViewSeconds:    policy.MinimumViewSeconds,
		RewardExpirySeconds:   policy.RewardExpirySeconds,
		CreatorDailyPointsCap: policy.CreatorDailyPointsCap,
		DailyLimitTimezone:    "UTC",
		SubscriberConversion:  policy.SubscriberConversion,
		Rules:                 append([]CreatorRewardRule{}, policy.Rules...),
	}
	if _, e = telemetryActor(ctx, tx, a, now); errors.Is(e, ErrForbidden) {
		out.Reason = "CURRENT_SESSION_AND_ANALYTICS_CONSENT_REQUIRED"
		return finish()
	} else if e != nil {
		return out, e
	}
	if out.Enrollment.Enrolled {
		var key *string
		var retained time.Time
		e = tx.QueryRow(ctx, `SELECT e.key_id,e.retain_until FROM social.creator_reward_accounts a JOIN social.creator_reward_enrollments e ON e.id=a.enrollment_id WHERE a.tenant_id=$1 AND a.country=$2 AND a.creator_id=$3`, a.TenantID, a.Country, a.Subject).Scan(&key, &retained)
		if e != nil {
			return out, e
		}
		if key == nil || s.creatorDeviceCipher.keys[*key] == nil || !now.Before(retained) {
			out.Eligible = true
			out.Reason = "ENROLLMENT_REFRESH_REQUIRED"
			return finish()
		}
	}
	out.Eligible = true
	out.Reason = ""
	return finish()
}
func (s *PostgresService) EnrollCreatorRewards(ctx context.Context, a Actor, key string, revision int64, enrolled bool) (CreatorEnrollment, bool, error) {
	var out CreatorEnrollment
	if !validKey(key) || revision < 0 {
		return out, false, ErrInvalidRequest
	}
	tx, e := s.telemetryBegin(ctx, a)
	if e != nil {
		return out, false, e
	}
	defer tx.Rollback(ctx)
	if e = socialCommandLock(ctx, tx, a, "creator-enrollment", key); e != nil {
		return out, false, e
	}
	fp := digest(struct {
		Revision        int64
		Enrolled        bool
		Session, Device string
	}{revision, enrolled, a.SessionID, deviceFingerprint(a.DeviceReference)})
	if found, e := s.loadSocialReplay(ctx, tx, a, "creator-enrollment", key, fp, &out); e != nil {
		return out, false, e
	} else if found {
		return out, true, nil
	}
	now, e := telemetryNow(ctx, tx, s.Now())
	if e != nil {
		return out, false, e
	}
	var consent int64
	if enrolled {
		if consent, e = telemetryActor(ctx, tx, a, now); e != nil {
			return out, false, e
		}
	}
	if !enrolled {
		if e = telemetrySessionWithoutAnalytics(ctx, tx, a, now); e != nil {
			return out, false, e
		}
	}
	var policy CreatorRewardPolicy
	if enrolled {
		policy, _, e = loadRewardPolicy(ctx, tx, a.TenantID, a.Country)
		if e != nil {
			return out, false, e
		}
		if !policy.Enabled {
			return out, false, ErrRewardsUnavailable
		}
	}
	previous, e := creatorEnrollment(ctx, tx, a)
	if e != nil {
		return out, false, e
	}
	if previous.Revision != revision {
		return out, false, ErrConflict
	}
	id := ""
	if enrolled {
		id = uuid.NewString()
		keyID, cipher, e := s.creatorDeviceCipher.seal(a.TenantID, a.Country, a.Subject, id, a.DeviceReference, revision+1)
		if e != nil {
			return out, false, e
		}
		_, e = tx.Exec(ctx, `INSERT INTO social.creator_reward_enrollments(id,tenant_id,country,creator_id,revision,device_hash,device_ciphertext,key_id,session_id,consent_version,created_at,retain_until)VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`, id, a.TenantID, a.Country, a.Subject, revision+1, deviceFingerprint(a.DeviceReference), cipher, keyID, a.SessionID, consent, now, now.Add(time.Duration(policy.TelemetryRetentionDays)*24*time.Hour))
		if e != nil {
			return out, false, e
		}
	}
	_, e = tx.Exec(ctx, `INSERT INTO social.creator_reward_accounts(tenant_id,country,creator_id,revision,enrollment_id,enrolled,updated_at)VALUES($1,$2,$3,$4,NULLIF($5,'')::uuid,$6,$7)ON CONFLICT(tenant_id,country,creator_id)DO UPDATE SET revision=EXCLUDED.revision,enrollment_id=EXCLUDED.enrollment_id,enrolled=EXCLUDED.enrolled,updated_at=EXCLUDED.updated_at`, a.TenantID, a.Country, a.Subject, revision+1, id, enrolled, now)
	if e != nil {
		return out, false, e
	}
	out = CreatorEnrollment{Revision: revision + 1, Enrolled: enrolled, UpdatedAt: now}
	if e = storeSocialReplay(ctx, tx, a, "creator-enrollment", key, fp, out, now); e != nil {
		return out, false, e
	}
	return out, false, tx.Commit(ctx)
}
