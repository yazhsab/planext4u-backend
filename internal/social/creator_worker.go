package social

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

type creatorWork struct {
	ID, Tenant, Country, Creator, Event, Enrollment, Key, Session, DeviceHash, State string
	Cipher                                                                           []byte
	Revision, Points                                                                 int64
	Expires, Until                                                                   time.Time
}

// ProcessCreatorRewards releases the claim lease transaction before calling the
// independent wallet. Wallet receipt reconciliation precedes every expiry check.
func (s *PostgresService) ProcessCreatorRewards(ctx context.Context, limit int) (int, error) {
	if limit < 1 || limit > 100 {
		return 0, ErrInvalidRequest
	}
	if !s.creatorRewards.Load() {
		return 0, nil
	}
	rewarder, ok := s.rewarder.(CreatorRewarder)
	if !ok {
		return 0, ErrRewardsUnavailable
	}
	lease := uuid.NewString()
	tx, e := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if e != nil {
		return 0, e
	}
	defer tx.Rollback(ctx)
	rows, e := tx.Query(ctx, `WITH due AS(SELECT id FROM social.creator_reward_claims WHERE state IN('WAITING_BUDGET','PENDING')AND next_attempt_at<=clock_timestamp()AND(lease_until IS NULL OR lease_until<=clock_timestamp())ORDER BY next_attempt_at,id FOR UPDATE SKIP LOCKED LIMIT $1)UPDATE social.creator_reward_claims c SET lease_owner=$2,lease_until=clock_timestamp()+interval '1 minute',attempts=c.attempts+1 FROM due WHERE c.id=due.id RETURNING c.id::text`, limit, lease)
	if e != nil {
		return 0, e
	}
	ids := []string{}
	for rows.Next() {
		var id string
		if e = rows.Scan(&id); e != nil {
			rows.Close()
			return 0, e
		}
		ids = append(ids, id)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return 0, e
	}
	if e = tx.Commit(ctx); e != nil {
		return 0, e
	}
	processed := 0
	for _, id := range ids {
		ready, workErr := s.reserveCreatorClaim(ctx, id, lease)
		if workErr != nil {
			if e = s.deferCreatorClaim(ctx, id, lease, "AUTHORITY_UNAVAILABLE", time.Minute); e != nil {
				return processed, e
			}
			return processed, workErr
		}
		if !ready {
			continue
		}
		var w creatorWork
		e = s.pool.QueryRow(ctx, `SELECT c.id::text,c.tenant_id::text,c.country,COALESCE(c.creator_id::text,''),c.reward_event_id::text,c.enrollment_id::text,e.key_id,e.device_ciphertext,e.revision,c.points,c.expires_at,c.authorize_until,e.session_id,c.device_hash,c.state FROM social.creator_reward_claims c JOIN social.creator_reward_enrollments e ON e.id=c.enrollment_id WHERE c.id=$1 AND c.lease_owner=$2`, id, lease).Scan(&w.ID, &w.Tenant, &w.Country, &w.Creator, &w.Event, &w.Enrollment, &w.Key, &w.Cipher, &w.Revision, &w.Points, &w.Expires, &w.Until, &w.Session, &w.DeviceHash, &w.State)
		if errors.Is(e, pgx.ErrNoRows) {
			continue
		}
		if e != nil {
			return processed, e
		}
		scope := wallet.Scope{TenantID: w.Tenant, Country: w.Country, CustomerID: w.Creator}
		command := "social-reward-" + w.Event
		receipt, found, lookupErr := rewarder.FindCreditByCommand(ctx, scope, command)
		if lookupErr != nil {
			_ = s.deferCreatorClaim(ctx, id, lease, "WALLET_RECEIPT_UNAVAILABLE", time.Minute)
			return processed, lookupErr
		}
		if found {
			if receipt.Type != wallet.EntryCredit || receipt.DeltaPoints != w.Points || receipt.SourceReference != "social-creator:"+id || receipt.OriginalExpiryAt == nil || !receipt.OriginalExpiryAt.Equal(w.Expires) {
				if e = s.finishCreatorClaim(ctx, id, lease, "REQUIRES_REVIEW", "RECEIPT_MISMATCH", receipt.ID); e != nil {
					return processed, e
				}
				continue
			}
			if e = s.finishCreatorClaim(ctx, id, lease, "APPLIED", "", receipt.ID); e != nil {
				return processed, e
			}
			processed++
			continue
		}
		now := s.Now()
		if !now.Before(w.Expires) || !now.Before(w.Until) {
			if e = s.finishCreatorClaim(ctx, id, lease, "EXPIRED", "AUTHORIZATION_EXPIRED", ""); e != nil {
				return processed, e
			}
			continue
		}
		device, openErr := s.creatorDeviceCipher.open(w.Key, w.Tenant, w.Country, w.Creator, w.Enrollment, w.Revision, w.Cipher)
		if openErr != nil {
			_ = s.deferCreatorClaim(ctx, id, lease, "DEVICE_KEY_UNAVAILABLE", time.Minute)
			return processed, openErr
		}
		entry, _, awardErr := rewarder.RewardCreatorThreshold(scope, command, "social-creator:"+id, device, w.Points, w.Expires)
		if awardErr == nil {
			if e = s.finishCreatorClaim(ctx, id, lease, "APPLIED", "", entry.ID); e != nil {
				return processed, e
			}
			processed++
			continue
		}
		var deferred *wallet.CreatorRewardDeferred
		switch {
		case errors.As(awardErr, &deferred):
			delay := deferred.RetryAt.Sub(s.Now())
			if delay < time.Second {
				delay = time.Second
			}
			e = s.deferCreatorClaim(ctx, id, lease, deferred.Reason, delay)
		case errors.Is(awardErr, wallet.ErrRewardNotEligible):
			e = s.deferCreatorClaim(ctx, id, lease, "WALLET_DEVICE_CAP_OR_COOLDOWN", time.Minute)
		case errors.Is(awardErr, wallet.ErrInvalidRequest):
			e = s.finishCreatorClaim(ctx, id, lease, "REQUIRES_REVIEW", "CLAIM_OR_RECEIPT_INVALID", "")
		default:
			e = s.deferCreatorClaim(ctx, id, lease, "WALLET_OUTCOME_UNAVAILABLE", time.Minute)
		}
		if e != nil {
			return processed, e
		}
	}
	return processed, nil
}
func (s *PostgresService) deferCreatorClaim(ctx context.Context, id, lease, reason string, delay time.Duration) error {
	_, e := s.pool.Exec(ctx, `UPDATE social.creator_reward_claims SET last_error=$3,next_attempt_at=clock_timestamp()+($4*interval '1 millisecond'),lease_owner=NULL,lease_until=NULL WHERE id=$1 AND lease_owner=$2 AND state IN('PENDING','WAITING_BUDGET')`, id, lease, reason, delay.Milliseconds())
	return e
}
func (s *PostgresService) finishCreatorClaim(ctx context.Context, id, lease, state, reason, entry string) error {
	tx, e := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	tag, e := tx.Exec(ctx, `UPDATE social.creator_reward_claims SET state=$3,last_error=$4,wallet_entry_id=NULLIF($5,'')::uuid,lease_owner=NULL,lease_until=NULL WHERE id=$1 AND lease_owner=$2 AND state='PENDING'`, id, lease, state, reason, entry)
	if e != nil {
		return e
	}
	if tag.RowsAffected() == 1 {
		status := "REJECTED"
		if state == "APPLIED" {
			status = "APPLIED"
		}
		_, e = tx.Exec(ctx, `UPDATE social.reward_events SET status=$2,wallet_entry_id=NULLIF($3,'')::uuid,last_error=$4,updated_at=clock_timestamp()WHERE creator_claim_id=$1`, id, status, entry, reason)
		if e != nil {
			return e
		}
	}
	return tx.Commit(ctx)
}
