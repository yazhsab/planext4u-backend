package social

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func creatorBudgetLock(ctx context.Context, tx pgx.Tx, tenant, country, creator string) error {
	_, e := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "creator-budget:"+tenant+":"+country+":"+creator)
	return e
}
func (s *PostgresService) createThresholdClaims(ctx context.Context, tx pgx.Tx, a Actor, source telemetrySource, metric string, now time.Time, p CreatorRewardPolicy) error {
	if e := creatorBudgetLock(ctx, tx, a.TenantID, a.Country, source.Creator); e != nil {
		return e
	}
	var enrollment, device string
	var enrolledAt time.Time
	e := tx.QueryRow(ctx, `SELECT e.id::text,e.device_hash,e.created_at FROM social.creator_reward_accounts a JOIN social.creator_reward_enrollments e ON e.id=a.enrollment_id WHERE a.tenant_id=$1 AND a.country=$2 AND a.creator_id=$3 AND a.enrolled AND e.retain_until>$4`, a.TenantID, a.Country, source.Creator, now).Scan(&enrollment, &device, &enrolledAt)
	if e == pgx.ErrNoRows {
		return nil
	}
	if e != nil {
		return e
	}
	for _, rule := range p.Rules {
		if rule.SourceKind != source.Kind || rule.Metric != metric {
			continue
		}
		rows, e := tx.Query(ctx, `SELECT e.id::text FROM social.verified_interaction_events e WHERE e.tenant_id=$1 AND e.country=$2 AND e.creator_id=$3 AND e.source_kind=$4 AND e.source_id=$5 AND e.metric=$6 AND e.created_at>=$7 AND e.retain_until>$8 AND e.policy_id=$10 AND e.policy_revision=$11 AND social.verified_event_current(e.id,$8) ORDER BY e.created_at,e.id LIMIT $9`, a.TenantID, a.Country, source.Creator, source.Kind, source.ID, metric, enrolledAt, now, rule.UniqueActorThreshold, p.ID, p.Revision)
		if e != nil {
			return e
		}
		events := []string{}
		for rows.Next() {
			var id string
			if e = rows.Scan(&id); e != nil {
				rows.Close()
				return e
			}
			events = append(events, id)
		}
		e = rows.Err()
		rows.Close()
		if e != nil {
			return e
		}
		if int64(len(events)) < rule.UniqueActorThreshold {
			continue
		}
		id := uuid.NewString()
		proof, _ := json.Marshal(map[string]any{"version": "social-creator-threshold-v1", "source_kind": source.Kind, "source_id": source.ID, "source_fingerprint": source.Fingerprint, "rule_id": rule.ID, "metric": metric, "qualified_event_ids": events})
		policyRaw, _ := json.Marshal(p)
		ruleRaw, _ := json.Marshal(rule)
		_, e = tx.Exec(ctx, `INSERT INTO social.creator_reward_claims(id,tenant_id,country,creator_id,creator_hash,source_kind,source_id,rule_id,metric,threshold,qualified_actor_count,points,policy_id,policy_revision,policy_snapshot,rule_snapshot,proof,proof_fingerprint,enrollment_id,device_hash,state,earned_at,expires_at,authorize_until,next_attempt_at)VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$10,$11,$12,$13,$14,$15,$16,encode(sha256(convert_to($16::jsonb::text,'UTF8')),'hex'),$17,$18,'WAITING_BUDGET',$19,$20,$21,$19)ON CONFLICT DO NOTHING`, id, a.TenantID, a.Country, source.Creator, deviceFingerprint(a.TenantID+":"+a.Country+":"+source.Creator), source.Kind, source.ID, rule.ID, metric, rule.UniqueActorThreshold, rule.Points, p.ID, p.Revision, policyRaw, ruleRaw, proof, enrollment, device, now, now.Add(time.Duration(p.RewardExpirySeconds)*time.Second), now.Add(time.Duration(p.TelemetryRetentionDays)*24*time.Hour))
		if e != nil {
			return e
		}
	}
	return nil
}

// reserveCreatorClaim serializes pending + applied liabilities before scheduling
// an independent wallet call. The SQL admission repeats this at actual append.
func (s *PostgresService) reserveCreatorClaim(ctx context.Context, id, lease string) (bool, error) {
	tx, e := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if e != nil {
		return false, e
	}
	defer tx.Rollback(ctx)
	var tenant, country, creator string
	e = tx.QueryRow(ctx, `SELECT tenant_id::text,country,COALESCE(creator_id::text,'') FROM social.creator_reward_claims WHERE id=$1`, id).Scan(&tenant, &country, &creator)
	if e != nil {
		return false, e
	}
	if e = telemetryLocks(ctx, tx, tenant, country, false); e != nil {
		return false, e
	}
	if e = socialPolicyLock(ctx, tx, tenant, country, false); e != nil {
		return false, e
	}
	if e = creatorBudgetLock(ctx, tx, tenant, country, creator); e != nil {
		return false, e
	}
	now, e := telemetryNow(ctx, tx, s.Now())
	if e != nil {
		return false, e
	}
	var state string
	var amount int64
	var earned, expires, until time.Time
	var oldEvent string
	e = tx.QueryRow(ctx, `SELECT state,points,earned_at,expires_at,authorize_until,COALESCE(reward_event_id::text,'')FROM social.creator_reward_claims WHERE id=$1 AND lease_owner=$2 FOR UPDATE`, id, lease).Scan(&state, &amount, &earned, &expires, &until, &oldEvent)
	if e == pgx.ErrNoRows {
		return false, nil
	}
	if e != nil {
		return false, e
	}
	if state != "WAITING_BUDGET" {
		return state == "PENDING", nil
	}
	if !now.Before(expires) || !now.Before(until) {
		_, e = tx.Exec(ctx, `UPDATE social.creator_reward_claims SET state='EXPIRED',last_error='AUTHORIZATION_EXPIRED',lease_owner=NULL,lease_until=NULL WHERE id=$1`, id)
		if e != nil {
			return false, e
		}
		return false, tx.Commit(ctx)
	}
	policy, _, e := loadRewardPolicy(ctx, tx, tenant, country)
	if e != nil {
		return false, e
	}
	if !policy.Enabled {
		return false, ErrRewardsUnavailable
	}
	day := now.UTC().Truncate(24 * time.Hour)
	_, e = tx.Exec(ctx, `INSERT INTO social.creator_reward_day_budgets(tenant_id,country,creator_id,budget_day,limit_points,policy_id,policy_revision,created_at)VALUES($1,$2,$3,$4,$5,$6,$7,$8)ON CONFLICT DO NOTHING`, tenant, country, creator, day, policy.CreatorDailyPointsCap, policy.ID, policy.Revision, now)
	if e != nil {
		return false, e
	}
	var limit, used int64
	e = tx.QueryRow(ctx, `SELECT LEAST(b.limit_points,$5),COALESCE((SELECT sum(c.points)FROM social.creator_reward_claims c WHERE c.tenant_id=b.tenant_id AND c.country=b.country AND c.creator_id=b.creator_id AND c.budget_day=b.budget_day AND c.state IN('PENDING','APPLIED')),0)FROM social.creator_reward_day_budgets b WHERE b.tenant_id=$1 AND b.country=$2 AND b.creator_id=$3 AND b.budget_day=$4`, tenant, country, creator, day, policy.CreatorDailyPointsCap).Scan(&limit, &used)
	if e != nil {
		return false, e
	}
	var review bool
	if e = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM social.creator_reward_claims WHERE tenant_id=$1 AND country=$2 AND creator_id=$3 AND state='REQUIRES_REVIEW')`, tenant, country, creator).Scan(&review); e != nil {
		return false, e
	}
	if review {
		return false, ErrRewardsUnavailable
	}
	if used > limit-amount {
		_, e = tx.Exec(ctx, `UPDATE social.creator_reward_claims SET last_error='DAILY_CAP',next_attempt_at=$2,lease_owner=NULL,lease_until=NULL WHERE id=$1`, id, day.Add(24*time.Hour))
		if e != nil {
			return false, e
		}
		return false, tx.Commit(ctx)
	}
	event := uuid.NewString()
	_, e = tx.Exec(ctx, `INSERT INTO social.reward_events(id,tenant_id,country,actor_identity_id,event_reference,device_reference,points,expires_at,status,next_attempt_at,created_at,updated_at,creator_claim_id)VALUES($1,$2,$3,$4,$5,'creator-encrypted',$6,$7,'PENDING',$8,$8,$8,$9)`, event, tenant, country, creator, "social-creator:"+id, amount, expires, now, id)
	if e != nil {
		return false, e
	}
	_, e = tx.Exec(ctx, `UPDATE social.creator_reward_claims SET state='PENDING',reward_event_id=$2,budget_day=$3 WHERE id=$1`, id, event, day)
	if e != nil {
		return false, e
	}
	return true, tx.Commit(ctx)
}
