package main

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

type adminNewActivityAuthority interface{ EnableNewActivity(context.Context) error }

// Explicit startup pairing; disabled retains compatibility with the208 cohort.
// Historical settlement/payout authority is intentionally outside this adapter.
func configureAdminNewActivity(ctx context.Context, lookup func(string) (string, bool), authorities ...adminNewActivityAuthority) error {
	raw, ok := lookup("PARTICIPANT_NEW_ACTIVITY_ENABLED")
	if !ok || strings.TrimSpace(raw) == "" {
		return nil
	}
	enabled, err := strconv.ParseBool(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf("invalid prospective activity configuration")
	}
	if !enabled {
		return nil
	}
	if len(authorities) == 0 {
		return fmt.Errorf("prospective activity authority is unavailable")
	}
	for _, authority := range authorities {
		if authority == nil {
			return fmt.Errorf("prospective activity authority is unavailable")
		}
		if err = authority.EnableNewActivity(ctx); err != nil {
			return fmt.Errorf("pair prospective activity authority: %w", err)
		}
	}
	return nil
}
