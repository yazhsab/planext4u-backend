package fulfillment

import "errors"

var (
	ErrPayoutAuthority   = errors.New("settlement payout requires authenticated provider authority")
	ErrPayoutUnavailable = errors.New("settlement payout provider is unavailable")
)
