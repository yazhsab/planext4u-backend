package social

import (
	"context"
	"sort"

	"github.com/jackc/pgx/v5"
)

// PurgeCreatorTelemetry bounds identifiable evidence retention. Pending wallet
// outcomes retain the minimum encrypted recovery context until reconciled; this
// never extends the original authorization or credit expiry.
func (s *PostgresService) PurgeCreatorTelemetry(ctx context.Context, limit int) (int, error) {
	if ctx == nil || limit < 1 || limit > 1000 {
		return 0, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, socialOperationTimeout)
	defer cancel()
	rows, e := s.pool.Query(ctx, `SELECT DISTINCT tenant_id::text,country FROM social.verified_interaction_events WHERE retain_until<=clock_timestamp() UNION SELECT DISTINCT tenant_id::text,country FROM social.qualified_view_sessions WHERE retain_until<=clock_timestamp() UNION SELECT DISTINCT e.tenant_id::text,e.country FROM social.creator_reward_enrollments e WHERE e.retain_until<=clock_timestamp() AND e.device_ciphertext IS NOT NULL AND NOT EXISTS(SELECT 1 FROM social.creator_reward_claims c WHERE c.enrollment_id=e.id AND c.state IN('PENDING','WAITING_BUDGET')) UNION SELECT DISTINCT tenant_id::text,country FROM social.follows WHERE requester_device_retain_until<=clock_timestamp()AND requester_device_ciphertext IS NOT NULL ORDER BY 1,2 LIMIT $1`, limit)
	if e != nil {
		return 0, e
	}
	type scope struct{ tenant, country string }
	scopes := []scope{}
	for rows.Next() {
		var v scope
		if e = rows.Scan(&v.tenant, &v.country); e != nil {
			rows.Close()
			return 0, e
		}
		scopes = append(scopes, v)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return 0, e
	}
	sort.Slice(scopes, func(i, j int) bool { return scopes[i].tenant+scopes[i].country < scopes[j].tenant+scopes[j].country })
	count := 0
	for _, v := range scopes {
		tx, e := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
		if e != nil {
			return count, e
		}
		if e = telemetryLocks(ctx, tx, v.tenant, v.country, true); e != nil {
			tx.Rollback(ctx)
			return count, e
		}
		changed := 0
		for _, query := range []string{
			`WITH due AS(SELECT id FROM social.verified_interaction_events WHERE tenant_id=$1 AND country=$2 AND retain_until<=clock_timestamp()ORDER BY retain_until,id LIMIT $3)DELETE FROM social.verified_interaction_events e USING due WHERE e.id=due.id`,
			`WITH due AS(SELECT id FROM social.qualified_view_sessions WHERE tenant_id=$1 AND country=$2 AND retain_until<=clock_timestamp()ORDER BY retain_until,id LIMIT $3)DELETE FROM social.qualified_view_sessions v USING due WHERE v.id=due.id`,
			`WITH due AS(SELECT id FROM social.follows WHERE tenant_id=$1 AND country=$2 AND requester_device_retain_until<=clock_timestamp()AND requester_device_ciphertext IS NOT NULL ORDER BY requester_device_retain_until,id LIMIT $3)UPDATE social.follows f SET requester_device_hash=NULL,requester_device_ciphertext=NULL,requester_device_key_id=NULL,requester_device_verified=false,requester_session_id='' FROM due WHERE f.id=due.id`,
			`WITH due AS(SELECT e.id FROM social.creator_reward_enrollments e WHERE e.tenant_id=$1 AND e.country=$2 AND e.retain_until<=clock_timestamp()AND e.device_ciphertext IS NOT NULL AND NOT EXISTS(SELECT 1 FROM social.creator_reward_claims c WHERE c.enrollment_id=e.id AND c.state IN('PENDING','WAITING_BUDGET'))ORDER BY e.retain_until,e.id LIMIT $3)UPDATE social.creator_reward_enrollments e SET device_ciphertext=NULL,key_id=NULL,device_hash=NULL FROM due WHERE e.id=due.id`,
		} {
			tag, err := tx.Exec(ctx, query, v.tenant, v.country, limit-count-changed)
			if err != nil {
				tx.Rollback(ctx)
				return count, err
			}
			changed += int(tag.RowsAffected())
			if count+changed >= limit {
				break
			}
		}
		if e = tx.Commit(ctx); e != nil {
			return count, e
		}
		count += changed
		if count >= limit {
			break
		}
	}
	return count, nil
}
