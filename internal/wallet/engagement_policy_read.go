package wallet

// EngagementRewardLimits returns the immutable configured policy by value.
// It does not grant credit authority or bypass the shared-device budget.
func (s *PostgresService) EngagementRewardLimits() RewardPolicy { return s.rewardPolicy }
func (s *Service) EngagementRewardLimits() RewardPolicy         { return s.rewardPolicy }
