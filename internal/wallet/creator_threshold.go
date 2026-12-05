package wallet

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

type CreatorRewardDeferred struct {
	Reason  string
	RetryAt time.Time
}

func (e *CreatorRewardDeferred) Error() string {
	return "creator reward awaiting current authority: " + e.Reason
}

// RewardCreatorThreshold is deliberately distinct from generic engagement
// credit. A verified immutable social claim and creator-day reservation must
// authorize it in the same transaction as the actual wallet append.
func (s *PostgresService) RewardCreatorThreshold(scope Scope, key, event, device string, points int64, expires time.Time) (LedgerEntry, bool, error) {
	if !strings.HasPrefix(event, "social-creator:") {
		return LedgerEntry{}, false, ErrInvalidRequest
	}
	return s.rewardEngagement(scope, key, event, device, points, expires, func(ctx context.Context, tx pgx.Tx, scope Scope, key, event, device string, points int64, expires, now time.Time) error {
		digest := sha256.Sum256([]byte(device))
		var result string
		e := tx.QueryRow(ctx, `SELECT social.authorize_creator_award($1,$2,$3,$4,$5,$6,$7,$8,$9)`, scope.TenantID, scope.Country, scope.CustomerID, key, event, hex.EncodeToString(digest[:]), points, expires, now).Scan(&result)
		if e != nil {
			return e
		}
		switch result {
		case "AUTHORIZED":
			return nil
		case "CLAIM_INVALID":
			return ErrInvalidRequest
		case "DAILY_CAP":
			return &CreatorRewardDeferred{Reason: result, RetryAt: now.UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)}
		default:
			return &CreatorRewardDeferred{Reason: result, RetryAt: now.Add(time.Minute)}
		}
	})
}
