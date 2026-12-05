package advertising

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"time"
)

// RefreshProofs claims and commits before contacting Google. Success only renews
// exact approved terms; it cannot enable or change a policy.
func (s *Service) RefreshProofs(ctx context.Context, limit int) (int, error) {
	if ctx == nil || limit < 1 || limit > 100 {
		return 0, ErrInvalid
	}
	done := 0
	for range limit {
		token := uuid.NewString()
		var raw []byte
		e := s.pool.QueryRow(ctx, `WITH due AS(SELECT j.policy_id FROM configuration.advertising_proof_refresh_jobs j JOIN configuration.advertising_placement_policies p ON p.id=j.policy_id AND p.revision=j.policy_revision WHERE p.enabled AND j.next_attempt_at<=clock_timestamp()AND(j.lease_until IS NULL OR j.lease_until<=clock_timestamp())ORDER BY j.next_attempt_at,j.policy_id LIMIT 1 FOR UPDATE OF j SKIP LOCKED),claimed AS(UPDATE configuration.advertising_proof_refresh_jobs j SET lease_token=$1,lease_until=clock_timestamp()+interval '1 minute',attempts=attempts+1 FROM due WHERE j.policy_id=due.policy_id RETURNING j.policy_id)SELECT p.snapshot FROM claimed c JOIN configuration.advertising_placement_policies p ON p.id=c.policy_id`, token).Scan(&raw)
		if errors.Is(e, pgx.ErrNoRows) {
			break
		}
		if e != nil {
			return done, e
		}
		var p PlacementPolicy
		if json.Unmarshal(raw, &p) != nil || !policyTermsValid(p.Terms) {
			return done, ErrUnavailable
		}
		proof, verifyErr := s.verify(ctx, p.Terms)
		tx, e := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
		if e != nil {
			return done, e
		}
		if e = adLock(ctx, tx, p.TenantID, p.Country, false); e != nil {
			tx.Rollback(ctx)
			return done, e
		}
		var current bool
		e = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM configuration.advertising_proof_refresh_jobs j JOIN configuration.advertising_placement_policies p ON p.id=j.policy_id WHERE j.policy_id=$1 AND j.policy_revision=$2 AND p.revision=$2 AND p.enabled AND j.lease_token=$3 AND j.lease_until>clock_timestamp())`, p.ID, p.Revision, token).Scan(&current)
		if e != nil {
			tx.Rollback(ctx)
			return done, e
		}
		if !current {
			tx.Rollback(ctx)
			continue
		}
		now, e := adNow(ctx, tx)
		if e != nil {
			tx.Rollback(ctx)
			return done, e
		}
		next, last := now.Add(time.Minute), "PROVIDER_UNAVAILABLE"
		if verifyErr == nil {
			if e = appendProof(ctx, tx, p, proof, now, s.proofLifetime); e != nil {
				tx.Rollback(ctx)
				return done, e
			}
			next, last = now.Add(23*time.Hour), ""
		}
		_, e = tx.Exec(ctx, `UPDATE configuration.advertising_proof_refresh_jobs SET lease_token=NULL,lease_until=NULL,last_error=$3,next_attempt_at=$4 WHERE policy_id=$1 AND lease_token=$2`, p.ID, token, last, next)
		if e != nil {
			tx.Rollback(ctx)
			return done, e
		}
		if e = tx.Commit(ctx); e != nil {
			return done, e
		}
		if verifyErr != nil {
			return done, verifyErr
		}
		done++
	}
	return done, nil
}
