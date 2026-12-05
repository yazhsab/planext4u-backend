package main

import (
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

// These protected settings must match the transaction wallet configuration.
// They limit policy publication; they do not enable a reward or set its amount.
func loadRewardPolicyLimits(lookup func(string) (string, bool)) (wallet.RewardPolicy, error) {
	limits := wallet.RewardPolicy{DailyDeviceCap: 100, Cooldown: time.Minute}
	if raw, _ := lookup("REWARD_DAILY_DEVICE_CAP"); strings.TrimSpace(raw) != "" {
		value, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		if err != nil || value < 0 {
			return limits, errors.New("REWARD_DAILY_DEVICE_CAP must be a nonnegative integer")
		}
		limits.DailyDeviceCap = value
	}
	if raw, _ := lookup("REWARD_COOLDOWN"); strings.TrimSpace(raw) != "" {
		value, err := time.ParseDuration(strings.TrimSpace(raw))
		if err != nil || value < 0 {
			return limits, errors.New("REWARD_COOLDOWN must be a nonnegative duration")
		}
		limits.Cooldown = value
	}
	return limits, nil
}
