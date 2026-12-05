package social

import (
	"context"
	"fmt"
	"sort"

	"github.com/jackc/pgx/v5"
)

// PreviewRewardPolicy validates an explicit draft against current immutable rule
// identities. It does not enroll anyone, count historical interactions or award.
func (s *PostgresService) PreviewRewardPolicy(ctx context.Context, tenant, country, target string, raw []byte) (CreatorRewardPolicy, error) {
	var in CreatorRewardPolicyInput
	var p CreatorRewardPolicy
	if ctx == nil || !rewardScope(tenant, country) || !rewardUUID(target) || len(raw) > 65536 || !decodeRewardJSON(raw, &in) || in.ExpectedRevision < 0 {
		return p, ErrInvalidRequest
	}
	p = CreatorRewardPolicy{ID: target, Revision: in.ExpectedRevision + 1, Enabled: in.Enabled, SubscriberConversion: in.SubscriberConversion, MinimumViewSeconds: in.MinimumViewSeconds, ViewSessionTTLSeconds: in.ViewSessionTTLSeconds, RewardExpirySeconds: in.RewardExpirySeconds, CreatorDailyPointsCap: in.CreatorDailyPointsCap, TelemetryRetentionDays: in.TelemetryRetentionDays, Rules: append([]CreatorRewardRule{}, in.Rules...)}
	sort.Slice(p.Rules, func(i, j int) bool { return p.Rules[i].ID < p.Rules[j].ID })
	if !rewardPolicyValid(p) {
		return CreatorRewardPolicy{}, ErrInvalidRequest
	}
	if e := s.validateCreatorPolicyLimits(p); e != nil {
		return CreatorRewardPolicy{}, e
	}
	tx, e := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadOnly})
	if e != nil {
		return CreatorRewardPolicy{}, e
	}
	defer tx.Rollback(ctx)
	if e = socialPolicyLock(ctx, tx, tenant, country, false); e != nil {
		return CreatorRewardPolicy{}, e
	}
	var currentID string
	var revision int64
	e = tx.QueryRow(ctx, `SELECT policy_id::text,revision FROM configuration.social_reward_policy_heads WHERE tenant_id=$1 AND country=$2`, tenant, country).Scan(&currentID, &revision)
	if e != nil && e != pgx.ErrNoRows {
		return CreatorRewardPolicy{}, e
	}
	if revision != in.ExpectedRevision || revision > 0 && currentID != target {
		return CreatorRewardPolicy{}, ErrConflict
	}
	for _, rule := range p.Rules {
		var changed bool
		e = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM configuration.social_reward_policies p CROSS JOIN LATERAL jsonb_array_elements(p.snapshot->'rules') r WHERE p.tenant_id=$1 AND p.country=$2 AND r->>'id'=$3 AND(r->>'source_kind'<>$4 OR r->>'metric'<>$5 OR r->>'unique_actor_threshold'<>$6 OR r->>'points'<>$7))`, tenant, country, rule.ID, rule.SourceKind, rule.Metric, fmt.Sprint(rule.UniqueActorThreshold), fmt.Sprint(rule.Points)).Scan(&changed)
		if e != nil {
			return CreatorRewardPolicy{}, e
		}
		if changed {
			return CreatorRewardPolicy{}, ErrConflict
		}
	}
	return p, nil
}
