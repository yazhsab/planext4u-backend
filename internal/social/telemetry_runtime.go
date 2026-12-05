package social

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// EnableCreatorRewards is startup-only and does not enable an unconfigured policy.
func (s *PostgresService) EnableCreatorRewards(enabled bool) { s.creatorRewards.Store(enabled) }
func (s *PostgresService) CreatorRewardsReady(ctx context.Context) error {
	if s.creatorDeviceCipher == nil || s.creatorDeviceCipher.keys[s.creatorDeviceCipher.current] == nil {
		return ErrRewardsUnavailable
	}
	if rewarder, ok := s.rewarder.(CreatorRewarder); !ok {
		return ErrRewardsUnavailable
	} else if e := rewarder.CreatorThresholdReady(ctx); e != nil {
		return e
	}
	for _, query := range []string{
		`SELECT id,lease_owner,lease_until FROM social.creator_reward_claims LIMIT 0`,
		`SELECT id,session_id,sequence,contiguous_ms FROM social.qualified_view_sessions LIMIT 0`,
		`SELECT id,session_id FROM social.verified_interaction_events LIMIT 0`,
		`SELECT identity.telemetry_session_is_current('','','','','',clock_timestamp())`,
		`SELECT id FROM media.sealed_social_asset_authority LIMIT 0`,
		`SELECT policy_id FROM configuration.social_reward_policy_heads LIMIT 0`,
	} {
		rows, e := s.pool.Query(ctx, query)
		if e != nil {
			return fmt.Errorf("creator reward authority: %w", e)
		}
		rows.Close()
		if e = rows.Err(); e != nil {
			return e
		}
	}
	return nil
}
func (s *PostgresService) telemetryBegin(ctx context.Context, a Actor) (pgx.Tx, error) {
	if !s.creatorRewards.Load() {
		return nil, ErrRewardsUnavailable
	}
	if !postgresSocialActor(a) || !validCustomer(a) || a.SessionID == "" || !safeID(a.SessionID) {
		return nil, ErrForbidden
	}
	tx, e := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if e != nil {
		return nil, e
	}
	if e = telemetryLocks(ctx, tx, a.TenantID, a.Country, true); e == nil {
		e = socialPolicyLock(ctx, tx, a.TenantID, a.Country, false)
	}
	if e != nil {
		tx.Rollback(ctx)
		return nil, e
	}
	return tx, nil
}
func telemetryNow(ctx context.Context, q telemetryQuery, clock time.Time) (time.Time, error) {
	var database time.Time
	if e := q.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&database); e != nil {
		return time.Time{}, e
	}
	// A caller clock may move forward, but cannot extend authority by backdating.
	if database.After(clock) {
		clock = database
	}
	return clock.UTC().Truncate(time.Microsecond), nil
}
func telemetryActor(ctx context.Context, q telemetryQuery, a Actor, now time.Time) (int64, error) {
	version, e := telemetryPrivate(ctx, q, a.TenantID, a.Country, a.Subject, now, true)
	if e != nil {
		return 0, e
	}
	if a.SessionID == "" || !safeID(a.SessionID) || a.DeviceReference == "" || !safeID(a.DeviceReference) {
		return 0, ErrForbidden
	}
	var valid bool
	e = q.QueryRow(ctx, `SELECT identity.telemetry_session_is_current($1,$2,$3,$4,$5,$6)`, a.TenantID, a.Country, a.Subject, a.SessionID, a.DeviceReference, now).Scan(&valid)
	if e != nil {
		return 0, e
	}
	if !valid {
		return 0, ErrForbidden
	}
	return version, nil
}
func telemetryOptionalError(e error) bool {
	return errors.Is(e, ErrRewardsUnavailable) || errors.Is(e, ErrForbidden) || errors.Is(e, ErrNotFound)
}

func telemetrySessionWithoutAnalytics(ctx context.Context, q telemetryQuery, a Actor, now time.Time) error {
	if _, e := telemetryPrivate(ctx, q, a.TenantID, a.Country, a.Subject, now, false); e != nil {
		return e
	}
	var valid bool
	e := q.QueryRow(ctx, `SELECT identity.telemetry_session_is_current($1,$2,$3,$4,$5,$6)`, a.TenantID, a.Country, a.Subject, a.SessionID, a.DeviceReference, now).Scan(&valid)
	if e != nil {
		return e
	}
	if !valid {
		return ErrForbidden
	}
	return nil
}
