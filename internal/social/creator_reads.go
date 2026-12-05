package social

import (
	"context"
	"encoding/base64"
	"errors"
)

func (s *PostgresService) CreatorRewardHistory(ctx context.Context, a Actor, cursor string, limit int) (CreatorRewardPage, error) {
	out := CreatorRewardPage{Items: []CreatorReward{}}
	if limit == 0 {
		limit = 20
	}
	if limit < 1 || limit > 50 {
		return out, ErrInvalidRequest
	}
	after := ""
	if cursor != "" {
		raw, e := base64.RawURLEncoding.DecodeString(cursor)
		if e != nil || !rewardUUID(string(raw)) {
			return out, ErrInvalidRequest
		}
		after = string(raw)
	}
	if !s.creatorRewards.Load() {
		out.ProgramReason = "PROGRAM_UNAVAILABLE"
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
	policy, _, e := loadRewardPolicy(ctx, tx, a.TenantID, a.Country)
	if errors.Is(e, ErrRewardsUnavailable) {
		out.ProgramReason = "PROGRAM_UNAVAILABLE"
	} else if e != nil {
		return out, e
	} else {
		out.ProgramAvailable = policy.Enabled
		if !policy.Enabled {
			out.ProgramReason = "PROGRAM_DISABLED"
		}
	}
	if out.Enrollment, e = creatorEnrollment(ctx, tx, a); e != nil {
		return out, e
	}
	rows, e := tx.Query(ctx, `SELECT id::text,source_kind,source_id::text,rule_id::text,metric,threshold,qualified_actor_count,points,state,earned_at,expires_at FROM social.creator_reward_claims WHERE tenant_id=$1 AND country=$2 AND creator_id=$3 AND($4='' OR id>NULLIF($4,'')::uuid)ORDER BY id LIMIT $5`, a.TenantID, a.Country, a.Subject, after, limit+1)
	if e != nil {
		return out, e
	}
	defer rows.Close()
	for rows.Next() {
		var v CreatorReward
		if e = rows.Scan(&v.ID, &v.SourceKind, &v.SourceID, &v.RuleID, &v.Metric, &v.Threshold, &v.QualifiedActorCount, &v.Points, &v.State, &v.EarnedAt, &v.ExpiresAt); e != nil {
			return out, e
		}
		out.Items = append(out.Items, v)
	}
	if e = rows.Err(); e != nil {
		return out, e
	}
	if len(out.Items) > limit {
		out.Items = out.Items[:limit]
		out.HasMore = true
		out.NextCursor = base64.RawURLEncoding.EncodeToString([]byte(out.Items[limit-1].ID))
	}
	return out, nil
}
func (s *PostgresService) ContentTelemetry(ctx context.Context, a Actor, kind, id string) (ContentTelemetry, error) {
	out := ContentTelemetry{SourceKind: kind, SourceID: id}
	tx, e := s.telemetryBegin(ctx, a)
	if e != nil {
		return out, e
	}
	defer tx.Rollback(ctx)
	now, e := telemetryNow(ctx, tx, s.Now())
	if e != nil {
		return out, e
	}
	if _, e = telemetryActor(ctx, tx, a, now); e != nil {
		return out, e
	}
	source, e := s.telemetrySource(ctx, tx, a, kind, id)
	if e != nil {
		return out, e
	}
	if source.Creator != a.Subject {
		return out, ErrForbidden
	}
	e = tx.QueryRow(ctx, `SELECT COALESCE(min(created_at),$6),count(*)FILTER(WHERE metric='QUALIFIED_VIEW'),count(*)FILTER(WHERE metric='LIKE'),count(*)FILTER(WHERE metric='COMMENT'),count(*)FILTER(WHERE metric='SHARE'),count(*)FILTER(WHERE metric='SUBSCRIBER_CONVERSION')FROM social.verified_interaction_events WHERE tenant_id=$1 AND country=$2 AND creator_id=$3 AND source_kind=$4 AND source_id=$5 AND retain_until>$6 AND social.verified_event_current(id,$6)`, a.TenantID, a.Country, a.Subject, kind, id, now).Scan(&out.WindowStartedAt, &out.QualifiedViews, &out.UniqueLikes, &out.UniqueComments, &out.UniqueShares, &out.NewSubscribers)
	out.SnapshotAt = now
	return out, e
}
func (s *PostgresService) CreatorPolicyWorkspace(ctx context.Context, tenant, country string) (CreatorPolicyWorkspace, error) {
	out := CreatorPolicyWorkspace{Country: country, Policies: []CreatorRewardPolicy{}}
	if !rewardScope(tenant, country) {
		return out, ErrInvalidRequest
	}
	policy, _, e := loadRewardPolicy(ctx, s.pool, tenant, country)
	if e == nil {
		out.Policies = append(out.Policies, policy)
	} else if !errors.Is(e, ErrRewardsUnavailable) {
		return out, e
	}
	e = s.pool.QueryRow(ctx, `SELECT COALESCE(sum(count)FILTER(WHERE state='PENDING'),0),COALESCE(sum(count)FILTER(WHERE state='WAITING_BUDGET'),0),COALESCE(sum(count)FILTER(WHERE state='APPLIED'),0),COALESCE(sum(count)FILTER(WHERE state IN('REJECTED','EXPIRED','REQUIRES_REVIEW')),0)FROM social.creator_reward_status_counts WHERE tenant_id=$1 AND country=$2`, tenant, country).Scan(&out.PendingClaims, &out.WaitingBudgetClaims, &out.AppliedClaims, &out.RejectedClaims)
	return out, e
}
