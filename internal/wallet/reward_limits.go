package wallet

// Subtraction avoids an overflow when a misconfigured reward is near int64's
// limit. A shared device budget must be serialized across customer accounts.
func rewardCapExceeded(used, points, cap int64) bool {
	return cap > 0 && (used < 0 || used > cap || points > cap-used)
}
