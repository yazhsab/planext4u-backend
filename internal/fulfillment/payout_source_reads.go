package fulfillment

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/settlementsource"
)

// Healthy batches require one verifier pass. If a batch contains a changed
// source, splitting isolates that credit without making every unaffected credit
// unavailable or issuing a wide source scan separately for each healthy row.
func validateEligibleEntries(ctx context.Context, tx pgx.Tx, validator settlementsource.Validator, scope settlementsource.Scope, entries []settlementsource.Entry) (map[string]bool, error) {
	result := map[string]bool{}
	if len(entries) == 0 {
		return result, nil
	}
	var validate func([]settlementsource.Entry) error
	validate = func(batch []settlementsource.Entry) error {
		if len(batch) == 0 {
			return nil
		}
		snapshot, err := validator(ctx, tx, scope, batch)
		if err == nil {
			var amount int64
			for _, e := range batch {
				var ok bool
				amount, ok = settlementAdd(amount, e.NetMinor)
				if !ok {
					return ErrPayoutAuthority
				}
			}
			if snapshot.AmountMinor != amount || len(snapshot.Fingerprint) != 64 {
				return ErrPayoutAuthority
			}
			for _, e := range batch {
				if e.Currency != snapshot.Currency {
					return ErrPayoutAuthority
				}
				result[e.ID] = true
			}
			return nil
		}
		if !errors.Is(err, settlementsource.ErrIneligible) && !errors.Is(err, settlementsource.ErrInvalid) {
			return err
		}
		if len(batch) == 1 {
			return nil
		}
		middle := len(batch) / 2
		if err = validate(batch[:middle]); err != nil {
			return err
		}
		return validate(batch[middle:])
	}
	for len(entries) > 0 {
		n := len(entries)
		if n > 500 {
			n = 500
		}
		if err := validate(entries[:n]); err != nil {
			return nil, err
		}
		entries = entries[n:]
	}
	return result, nil
}
