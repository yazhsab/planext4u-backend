package identity

import "context"

// SetRewardObserver installs a startup-only post-commit observer. It must never
// be changed while requests run. Eligibility and monetary effects belong to the
// observer's independent authority; this hook supplies no client award amounts.
func (service *Service) SetRewardObserver(observer func(context.Context, TrustedIdentity, bool)) {
	service.rewardObserver = observer
}

func (service *Service) observeReward(ctx context.Context, trusted TrustedIdentity, onboarding bool) {
	if service.rewardObserver == nil {
		return
	}
	// Authentication/profile/consent already committed. An auxiliary reward panic
	// must not make a client retry that committed identity operation.
	defer func() { _ = recover() }()
	service.rewardObserver(ctx, trusted, onboarding)
}
