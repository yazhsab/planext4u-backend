package onboardingreward

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/identity"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

func (s *Service) claim(ctx context.Context, id string) (record, bool, error) {
	now := s.clock().UTC()
	token := uuid.NewString()
	return scanRecord(s.pool.QueryRow(ctx, `WITH worker_clock AS MATERIALIZED(SELECT GREATEST($1::timestamptz,clock_timestamp()) now),
 due AS(SELECT c.id FROM identity.registration_reward_completions c CROSS JOIN worker_clock n WHERE c.state IN('AUTHORIZED','REVIEW_REQUIRED') AND (c.lease_until IS NULL OR c.lease_until<=n.now) AND (($2<>'' AND c.id::text=$2) OR ($2='' AND c.next_attempt_at<=n.now)) ORDER BY c.next_attempt_at,c.id LIMIT 1 FOR UPDATE OF c SKIP LOCKED)
 UPDATE identity.registration_reward_completions c SET lease_token=$3,lease_until=n.now+interval '1 minute',attempts=c.attempts+1,updated_at=n.now FROM due CROSS JOIN worker_clock n WHERE c.id=due.id RETURNING c.id::text,c.tenant_id,c.country,c.identity_id,c.event_kind,c.state,c.authorized_terms,c.authority_seal,c.lease_token::text,c.attempts`, now, id, token))
}
func (s *Service) release(ctx context.Context, v record) error {
	now := s.clock().UTC()
	r, e := s.pool.Exec(ctx, `WITH worker_clock AS MATERIALIZED(SELECT GREATEST($1::timestamptz,clock_timestamp()) now) UPDATE identity.registration_reward_completions c SET state='REVIEW_REQUIRED',lease_token=NULL,lease_until=NULL,next_attempt_at=n.now+$2*interval '1 second',updated_at=n.now FROM worker_clock n WHERE c.id=$3 AND c.lease_token=$4 AND c.state IN('AUTHORIZED','REVIEW_REQUIRED')`, now, 1<<min(v.attempts, 8), v.id, v.token)
	if e == nil && r.RowsAffected() != 1 {
		return ErrPending
	}
	return e
}
func (s *Service) process(ctx context.Context, v record) (wallet.OnboardingReceipt, error) {
	receipt, found, e := s.wallet.FindOnboardingReward(ctx, v.id)
	if e != nil {
		return receipt, e
	}
	if !found {
		var terms completionTerms
		if !decode(v.raw, &terms) || terms.ID != v.id || terms.Scope != v.scope || terms.EventKind != v.kind || !s.keys.verify(terms, v.seal) {
			return receipt, ErrIneligible
		}
		receipt, _, e = s.wallet.AwardOnboardingReward(ctx, v.id)
		if e != nil {
			// A complete atomic batch may exist even when its committed acknowledgement
			// was lost. Lookup, never a second uncorrelated credit, resolves uncertainty.
			actual, exists, lookupErr := s.wallet.FindOnboardingReward(ctx, v.id)
			if lookupErr != nil {
				return receipt, lookupErr
			}
			if !exists {
				return receipt, e
			}
			receipt = actual
		}
	}
	if receipt.CompletionID != v.id || receipt.Scope != v.scope || receipt.EventKind != v.kind {
		return receipt, ErrConflict
	}
	for _, c := range receipt.Credits {
		actual, exists, e := s.wallet.FindCreditByCommand(ctx, c.Scope, c.CommandKey)
		if e != nil {
			return receipt, e
		}
		if !exists || actual.ID != c.Entry.ID || actual.Type != wallet.EntryCredit || actual.Category != c.Entry.Category || actual.SourceReference != c.Entry.SourceReference || actual.DeltaPoints != c.Entry.DeltaPoints || actual.OriginalExpiryAt == nil || c.Entry.OriginalExpiryAt == nil || !actual.OriginalExpiryAt.Equal(*c.Entry.OriginalExpiryAt) {
			return receipt, ErrConflict
		}
	}
	progress, _ := json.Marshal(map[string]string{"batch_id": receipt.BatchID})
	r, e := s.pool.Exec(ctx, `WITH worker_clock AS MATERIALIZED(SELECT GREATEST($2::timestamptz,clock_timestamp()) now) UPDATE identity.registration_reward_completions c SET state='SETTLED',progress=$1,lease_token=NULL,lease_until=NULL,next_attempt_at=NULL,updated_at=n.now FROM worker_clock n WHERE c.id=$3 AND c.lease_token=$4 AND c.lease_until>n.now AND c.state IN('AUTHORIZED','REVIEW_REQUIRED')`, progress, s.clock().UTC(), v.id, v.token)
	if e != nil {
		return receipt, e
	}
	if r.RowsAffected() != 1 {
		return receipt, ErrPending
	}
	return receipt, nil
}

// RunOnce resumes bounded immutable authorizations; it does not discover users
// and invent registration events or replace their original policy/expiry.
func (s *Service) RunOnce(ctx context.Context, limit int) (int, error) {
	if ctx == nil || limit < 1 || limit > 100 {
		return 0, ErrInvalid
	}
	done := 0
	var failure error
	for range limit {
		if e := ctx.Err(); e != nil {
			return done, e
		}
		v, found, e := s.claim(ctx, "")
		if e != nil {
			return done, e
		}
		if !found {
			break
		}
		attempt, cancel := context.WithTimeout(ctx, 30*time.Second)
		_, e = s.process(attempt, v)
		cancel()
		if e != nil {
			failure = errors.Join(ErrPending, e)
			if r := s.release(ctx, v); r != nil {
				return done, r
			}
		} else {
			done++
		}
	}
	return done, failure
}

type Status struct {
	Configured   bool          `json:"configured"`
	Country      string        `json:"country"`
	SnapshotAt   time.Time     `json:"snapshot_at"`
	Program      *ProgramTerms `json:"program,omitempty"`
	Registration View          `json:"registration"`
	Onboarding   View          `json:"onboarding"`
}

func (s *Service) Status(ctx context.Context, trusted identity.TrustedIdentity) (Status, error) {
	out := Status{Country: trusted.Country, Registration: View{EventKind: Registration, State: "NOT_STARTED"}, Onboarding: View{EventKind: Onboarding, State: "NOT_STARTED"}}
	if ctx == nil {
		return out, ErrInvalid
	}
	var now time.Time
	if e := s.pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); e != nil {
		return out, e
	}
	scope, _, _, e := liveActor(ctx, s.pool, trusted, now)
	if e != nil {
		return out, e
	}
	policy, _, e := currentPolicy(ctx, s.pool, scope)
	if e == nil {
		out.Configured = true
		out.Program = programTerms(policy)
	} else if !errors.Is(e, ErrDisabled) {
		return out, e
	}
	for _, kind := range []string{Registration, Onboarding} {
		v, found, e := scanRecord(s.pool.QueryRow(ctx, recordSelect+` WHERE tenant_id=$1 AND identity_id=$2 AND event_kind=$3`, scope.TenantID, scope.CustomerID, kind))
		if e != nil {
			return out, e
		}
		view := View{EventKind: kind, State: "NOT_STARTED"}
		if !out.Configured {
			view.State = "NOT_CONFIGURED"
		}
		if found {
			view.CompletionID = v.id
			view.State = "PENDING"
			receipt, exists, e := s.wallet.FindOnboardingReward(ctx, v.id)
			if e != nil {
				return out, e
			}
			if exists {
				if receipt.Scope != scope || receipt.EventKind != kind {
					return out, ErrConflict
				}
				view = receiptView(receipt)
			}
		}
		if kind == Registration {
			out.Registration = view
		} else {
			out.Onboarding = view
		}
	}
	// The observation includes every read above, including a policy published
	// while this status request was in flight. Use the same database clock as
	// publication rather than presenting an application-host timestamp as fact.
	if e = s.pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&out.SnapshotAt); e != nil {
		return out, e
	}
	out.SnapshotAt = out.SnapshotAt.UTC()
	return out, nil
}
