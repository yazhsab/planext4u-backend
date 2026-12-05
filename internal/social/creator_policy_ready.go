package social

import (
	"context"
	"fmt"

	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

// SetCreatorPolicyLimits configures the same immutable wallet budget used by the
// credit runtime, for an admin-only policy service without wallet credentials.
// It neither seeds policy points nor changes the wallet's configured limits.
func (s *PostgresService) SetCreatorPolicyLimits(limits wallet.RewardPolicy) error {
	if limits.DailyDeviceCap < 0 || limits.Cooldown < 0 {
		return ErrInvalidRequest
	}
	copy := limits
	s.creatorPolicyLimits = &copy
	return nil
}
func (s *PostgresService) creatorLimits() (wallet.RewardPolicy, bool) {
	if reader, ok := s.rewarder.(interface{ EngagementRewardLimits() wallet.RewardPolicy }); ok {
		return reader.EngagementRewardLimits(), true
	}
	if s.creatorPolicyLimits != nil {
		return *s.creatorPolicyLimits, true
	}
	return wallet.RewardPolicy{}, false
}
func (s *PostgresService) validateCreatorPolicyLimits(p CreatorRewardPolicy) error {
	limits, ok := s.creatorLimits()
	if !ok {
		return ErrRewardsUnavailable
	}
	for _, r := range p.Rules {
		if limits.DailyDeviceCap > 0 && r.Points > limits.DailyDeviceCap {
			return ErrInvalidRequest
		}
	}
	return nil
}
func (s *PostgresService) CreatorPolicyReady(ctx context.Context) error {
	if ctx == nil {
		return ErrInvalidRequest
	}
	if _, ok := s.creatorLimits(); !ok {
		return ErrRewardsUnavailable
	}
	for _, query := range []string{
		`SELECT policy_id,revision FROM configuration.social_reward_policy_heads LIMIT 0`,
		`SELECT id,revision,snapshot->'rules',created_at FROM configuration.social_reward_policies LIMIT 0`,
		`SELECT change_id,requested_by,approved_by,payload FROM configuration.social_reward_policy_commands LIMIT 0`,
		`SELECT tenant_id,country,state,count FROM social.creator_reward_status_counts LIMIT 0`,
	} {
		rows, e := s.pool.Query(ctx, query)
		if e != nil {
			return fmt.Errorf("creator policy authority: %w", e)
		}
		rows.Close()
		if e = rows.Err(); e != nil {
			return e
		}
	}
	var writable bool
	e := s.pool.QueryRow(ctx, `SELECT has_table_privilege(current_user,'configuration.social_reward_policy_commands','INSERT')AND has_table_privilege(current_user,'configuration.social_reward_policies','INSERT')AND has_table_privilege(current_user,'configuration.social_reward_policy_heads','INSERT')AND has_column_privilege(current_user,'configuration.social_reward_policy_heads','revision','UPDATE')`).Scan(&writable)
	if e != nil {
		return e
	}
	if !writable {
		return ErrRewardsUnavailable
	}
	return nil
}
