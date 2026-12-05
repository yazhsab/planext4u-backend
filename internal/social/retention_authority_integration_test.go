//go:build integration

package social

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
)

func socialRestrictedSingleton(t *testing.T, ctx context.Context, root *pgxpool.Pool) *pgxpool.Pool {
	t.Helper()
	cfg := root.Config().Copy()
	cfg.MaxConns = 1
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, err := c.Exec(ctx, `SET ROLE planext4u_social_runtime`)
		return err
	}
	p, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}
func socialPrivacyExec(t *testing.T, ctx context.Context, p *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := p.Exec(ctx, sql, args...); err != nil {
		t.Fatal(err)
	}
}

func TestPostgresSocialRetentionUsesRestrictedImmutableCiphertextAndRunsWithRewardsOff(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "SOCIAL_RETENTION_DATABASE_TEST_URL")
	now := time.Now().UTC().Truncate(time.Microsecond)
	tenant, actor, peer, conversation := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	exec := func(q string, args ...any) { socialPrivacyExec(t, ctx, root, q, args...) }
	exec(`INSERT INTO social.conversations(id,tenant_id,country,participant_ids,requested_by_identity_id,status,created_at,updated_at)VALUES($1,$2,'IN',ARRAY[$3::uuid,$4::uuid],$3,'ACCEPTED',$5,$5)`, conversation, tenant, actor, peer, now)
	pool := socialRestrictedSingleton(t, ctx, root)
	service, _ := NewPostgresService(pool, func() time.Time { return now }, nil)
	if service.creatorRewards.Load() || service.creatorDeviceCipher != nil || service.callRelay != nil {
		t.Fatal("fixture unexpectedly enables collection/decryption")
	}
	if err := service.CallRetentionReady(ctx); err != nil {
		t.Fatal(err)
	}
	if err := service.CreatorRetentionReady(ctx); err != nil {
		t.Fatal(err)
	}
	call := func(expired bool) string {
		t.Helper()
		id := uuid.NewString()
		expiry := now.Add(time.Hour)
		if expired {
			expiry = now.Add(-time.Minute)
		}
		exec(`INSERT INTO social.call_sessions(id,tenant_id,country,conversation_id,initiator_identity_id,kind,status,expires_at,created_at,relay_receipts)VALUES($1,$2,'IN',$3,$4,'AUDIO','ENDED',$5,$6,'{"opaque-receipt":1}')`, id, tenant, conversation, actor, expiry, now.Add(-time.Hour))
		exec(`INSERT INTO social.call_relay_messages(id,tenant_id,country,call_id,sequence,sender_identity_id,signal_type,ciphertext,payload_fingerprint,command_digest,created_at,expires_at)VALUES($1,$2,'IN',$3,1,$4,'OFFER',$5,$6,$6,$7,$8)`, uuid.NewString(), tenant, id, actor, []byte(strings.Repeat("x", 32)), strings.Repeat("d", 64), now.Add(-time.Hour), expiry)
		return id
	}
	t.Run("ciphertext-remains-immutable-but-purge-works", func(t *testing.T) {
		expired, active := call(true), call(false)
		var writable bool
		if err := pool.QueryRow(ctx, `SELECT has_table_privilege(current_user,'social.call_relay_messages','UPDATE')`).Scan(&writable); err != nil || writable {
			t.Fatal("ciphertext mutation grant", writable, err)
		}
		_, err := pool.Exec(ctx, `UPDATE social.call_relay_messages SET ciphertext=ciphertext WHERE call_id=$1`, expired)
		var pg *pgconn.PgError
		if !errors.As(err, &pg) || pg.Code != "42501" {
			t.Fatal("actual ciphertext UPDATE was allowed", err)
		}
		if n, err := service.PurgeCallRelay(ctx, 1); err != nil || n != 1 {
			t.Fatal("restricted bounded purge", n, err)
		}
		var expiredCount, activeCount, cleared int
		if err = root.QueryRow(ctx, `SELECT (SELECT count(*)FROM social.call_relay_messages WHERE call_id=$1),(SELECT count(*)FROM social.call_relay_messages WHERE call_id=$2),(SELECT count(*)FROM social.call_sessions WHERE id=$1 AND relay_receipts='{}')`, expired, active).Scan(&expiredCount, &activeCount, &cleared); err != nil || expiredCount != 0 || activeCount != 1 || cleared != 1 {
			t.Fatal(expiredCount, activeCount, cleared, err)
		}
	})
	t.Run("nonblocking-concurrent-bounded-workers", func(t *testing.T) {
		for i := 0; i < 8; i++ {
			call(true)
		}
		tx, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('social-call-relay-retention-v1',0))`); err != nil {
			t.Fatal(err)
		}
		n, err := service.PurgeCallRelay(ctx, 2)
		tx.Rollback(ctx)
		if err != nil || n != 0 {
			t.Fatal("contending purger must not block/work", n, err)
		}
		other, _ := NewPostgresService(socialRestrictedSingleton(t, ctx, root), func() time.Time { return now }, nil)
		total := 0
		for i := 0; i < 8; i++ {
			var wg sync.WaitGroup
			counts := make(chan int, 2)
			errs := make(chan error, 2)
			for _, s := range []*PostgresService{service, other} {
				wg.Add(1)
				go func(s *PostgresService) { defer wg.Done(); n, e := s.PurgeCallRelay(ctx, 2); counts <- n; errs <- e }(s)
			}
			wg.Wait()
			close(counts)
			close(errs)
			for e := range errs {
				if e != nil {
					t.Fatal(e)
				}
			}
			for n := range counts {
				if n < 0 || n > 2 {
					t.Fatal("unbounded purge", n)
				}
				total += n
			}
		}
		if total != 8 {
			t.Fatal("concurrent purge double-counted or lost expired rows", total)
		}
	})
	t.Run("receipt-write-outage-rolls-back-ciphertext-delete", func(t *testing.T) {
		id := call(true)
		exec(`REVOKE UPDATE ON social.call_sessions FROM planext4u_social_runtime`)
		defer exec(`GRANT UPDATE ON social.call_sessions TO planext4u_social_runtime`)
		if err := service.CallRetentionReady(ctx); err == nil {
			t.Fatal("missing cleanup authority passed readiness")
		}
		if n, err := service.PurgeCallRelay(ctx, 10); err == nil || n != 0 {
			t.Fatal("partial cleanup acknowledged", n, err)
		}
		var exists bool
		if err := root.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM social.call_relay_messages WHERE call_id=$1)`, id).Scan(&exists); err != nil || !exists {
			t.Fatal("ciphertext was deleted before atomic receipt failure", exists, err)
		}
	})
	t.Run("creator-retention-without-rewards-or-keyring", func(t *testing.T) {
		for _, id := range []string{actor, peer} {
			exec(`INSERT INTO social.profiles(identity_id,tenant_id,country,handle,display_name,private,created_at,updated_at)VALUES($1,$2,'IN',$3,'Retention fixture',true,$4,$4)`, id, tenant, "retention_"+id[:8], now)
		}
		hash := strings.Repeat("a", 64)
		expired := now.Add(-time.Minute)
		created := now.Add(-time.Hour)
		event, view, follow, enrollment, pending := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
		exec(`INSERT INTO social.verified_interaction_events(id,tenant_id,country,actor_id,device_hash,session_id,consent_version,policy_id,policy_revision,creator_id,source_fingerprint,source_kind,source_id,metric,created_at,retain_until)VALUES($1,$2,'IN',$3,$4,'expired-session',1,$5,1,$6,$4,'POST',$7,'LIKE',$8,$9)`, event, tenant, actor, hash, uuid.NewString(), peer, uuid.NewString(), created, expired)
		exec(`INSERT INTO social.qualified_view_sessions(id,tenant_id,country,actor_id,device_hash,session_id,video,source_kind,source_id,creator_id,policy_id,policy_revision,source_fingerprint,consent_version,qualify_after,expires_at,retain_until,created_at)VALUES($1,$2,'IN',$3,$4,'expired-session',false,'POST',$5,$6,$7,1,$4,1,$8,$9,$9,$10)`, view, tenant, actor, hash, uuid.NewString(), peer, uuid.NewString(), created.Add(time.Second), expired, created)
		exec(`INSERT INTO social.follows(id,tenant_id,country,follower_identity_id,following_identity_id,status,created_at,updated_at,requester_device_hash,requester_device_ciphertext,requester_device_key_id,requester_device_retain_until,requester_session_id,requester_device_verified)VALUES($1,$2,'IN',$3,$4,'PENDING',$5,$5,$6,$7,'retired-key',$8,'expired-session',true)`, follow, tenant, actor, peer, created, hash, []byte("encrypted-context"), expired)
		for i, id := range []string{enrollment, pending} {
			exec(`INSERT INTO social.creator_reward_enrollments(id,tenant_id,country,creator_id,revision,session_id,consent_version,device_hash,device_ciphertext,key_id,created_at,retain_until)VALUES($1,$2,'IN',$3,$4,'expired-session',1,$5,$6,'retired-key',$7,$8)`, id, tenant, peer, int64(i+1), hash, []byte("encrypted-recovery-context"), created, expired)
		}
		exec(`INSERT INTO social.creator_reward_claims(id,tenant_id,country,creator_id,creator_hash,source_kind,source_id,rule_id,metric,threshold,qualified_actor_count,points,policy_id,policy_revision,policy_snapshot,rule_snapshot,proof,proof_fingerprint,enrollment_id,device_hash,state,earned_at,expires_at,authorize_until,next_attempt_at)VALUES($1,$2,'IN',$3,$4,'POST',$5,$6,'LIKE',1,1,1,$7,1,'{}','{}','{}',$4,$8,$4,'WAITING_BUDGET',$9,$10,$10,$9)`, uuid.NewString(), tenant, peer, hash, uuid.NewString(), uuid.NewString(), uuid.NewString(), pending, created, now.Add(time.Hour))
		n, err := service.PurgeCreatorTelemetry(ctx, 2)
		if err != nil || n != 2 {
			t.Fatal("bounded cleanup with collection off", n, err)
		}
		n, err = service.PurgeCreatorTelemetry(ctx, 100)
		if err != nil || n != 2 {
			t.Fatal("encrypted context cleanup with key absent", n, err)
		}
		var events, views int
		var followCleared, enrollmentCleared, pendingPreserved bool
		err = root.QueryRow(ctx, `SELECT (SELECT count(*)FROM social.verified_interaction_events WHERE id=$1),(SELECT count(*)FROM social.qualified_view_sessions WHERE id=$2),(SELECT requester_device_ciphertext IS NULL AND requester_session_id='' AND NOT requester_device_verified FROM social.follows WHERE id=$3),(SELECT device_ciphertext IS NULL AND key_id IS NULL AND device_hash IS NULL FROM social.creator_reward_enrollments WHERE id=$4),(SELECT device_ciphertext IS NOT NULL FROM social.creator_reward_enrollments WHERE id=$5)`, event, view, follow, enrollment, pending).Scan(&events, &views, &followCleared, &enrollmentCleared, &pendingPreserved)
		if err != nil || events != 0 || views != 0 || !followCleared || !enrollmentCleared || !pendingPreserved {
			t.Fatal(events, views, followCleared, enrollmentCleared, pendingPreserved, err)
		}
		if n, err = service.PurgeCreatorTelemetry(ctx, 1); err != nil || n != 0 {
			t.Fatal("pending recovery context counted as purgeable", n, err)
		}
		exec(`REVOKE DELETE ON social.verified_interaction_events FROM planext4u_social_runtime`)
		defer exec(`GRANT DELETE ON social.verified_interaction_events TO planext4u_social_runtime`)
		if err = service.CreatorRetentionReady(ctx); err == nil {
			t.Fatal("creator cleanup grant outage passed readiness")
		}
	})
}
