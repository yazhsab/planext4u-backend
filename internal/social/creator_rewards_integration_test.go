//go:build integration

package social

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

type creatorFixture struct {
	t                *testing.T
	ctx              context.Context
	pool, sp, wp, ap *pgxpool.Pool
	s, admin         *PostgresService
	wallet           *wallet.PostgresService
	ticks            atomic.Int64
	tenant           string
	creator          Actor
	actors           []Actor
	policy           CreatorRewardPolicyInput
	policyID         string
}

func newCreatorFixture(t *testing.T) *creatorFixture {
	t.Helper()
	dsn := os.Getenv("SOCIAL_CREATOR_DATABASE_TEST_URL")
	if dsn == "" {
		t.Skip("SOCIAL_CREATOR_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	t.Cleanup(cancel)
	pool, e := pgxpool.New(ctx, dsn)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(pool.Close)
	root := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if root == "" {
		root = "../../migrations"
	}
	all, e := migrations.Discover(root)
	if e != nil {
		t.Fatal(e)
	}
	c, e := pool.Acquire(ctx)
	if e != nil {
		t.Fatal(e)
	}
	runner, _ := migrations.NewRunner(c.Conn())
	e = runner.Up(ctx, all, "all")
	c.Release()
	if e != nil {
		t.Fatal(e)
	}
	f := &creatorFixture{t: t, ctx: ctx, pool: pool, tenant: uuid.NewString()}
	f.ticks.Store(time.Now().UTC().UnixNano())
	rolePool := func(role string) *pgxpool.Pool {
		cfg := pool.Config().Copy()
		cfg.MaxConns = 1
		cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
			_, e := c.Exec(ctx, `SET ROLE `+pgx.Identifier{role}.Sanitize())
			return e
		}
		p, e := pgxpool.NewWithConfig(ctx, cfg)
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(p.Close)
		return p
	}
	f.sp = rolePool("planext4u_social_runtime")
	f.wp = rolePool("planext4u_wallet_runtime")
	f.ap = rolePool("planext4u_admin_runtime")
	f.wallet, e = wallet.NewPostgresService(f.wp, f.now, wallet.RewardPolicy{DailyDeviceCap: 1000}, wallet.Program{})
	if e != nil {
		t.Fatal(e)
	}
	f.s, _ = NewPostgresService(f.sp, f.now, f.wallet)
	f.admin, _ = NewPostgresService(f.ap, f.now, f.wallet)
	f.s.EnableCreatorRewards(true)
	if e = f.s.SetCreatorDeviceKeys(map[string][]byte{"creator-key-0001": []byte(strings.Repeat("k", 32))}, "creator-key-0001"); e != nil {
		t.Fatal(e)
	}
	for i := 0; i < 8; i++ {
		a := Actor{TenantID: f.tenant, Country: "IN", Subject: uuid.NewString(), DeviceReference: "device-" + uuid.NewString(), SessionID: "session-" + uuid.NewString(), Roles: []string{"CUSTOMER"}}
		now := f.now()
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at)VALUES($1,$2,'LOCAL',$1,$3)`, []any{a.Subject, a.TenantID, now}},
			{`INSERT INTO identity.identity_roles(identity_id,role,granted_at)VALUES($1,'CUSTOMER',$2)`, []any{a.Subject, now}},
			{`INSERT INTO identity.sessions(id,identity_id,tenant_id,country,device_id,device_reference,refresh_expires_at,authenticated_at,last_seen_at)VALUES($1,$2,$3,'IN',$4,'private-reference',$5,$6,$6)`, []any{a.SessionID, a.Subject, a.TenantID, a.DeviceReference, now.Add(48 * time.Hour), now}},
			{`INSERT INTO identity.consent_evidence(evidence_id,identity_id,purpose,granted,policy_version,recorded_at,version)VALUES($1,$2,'ANALYTICS',true,'synthetic-test-only',$3,1)`, []any{uuid.NewString(), a.Subject, now}},
			{`INSERT INTO social.profiles(identity_id,tenant_id,country,handle,display_name,private,created_at,updated_at)VALUES($1,$2,'IN',$3,'Synthetic creator test',false,$4,$4)`, []any{a.Subject, a.TenantID, "member_" + strings.ReplaceAll(a.Subject, "-", "")[:16], now}},
		} {
			if _, e = pool.Exec(ctx, q.sql, q.args...); e != nil {
				t.Fatal(e)
			}
		}
		f.actors = append(f.actors, a)
	}
	f.creator = f.actors[0]
	if _, e = pool.Exec(ctx, `INSERT INTO social.policies(tenant_id,country,version,ranking_model,review_terms,story_ttl_seconds,reel_ttl_seconds,media_retention_seconds,presence_ttl_seconds,call_ttl_seconds,like_reward_points,follow_reward_points,share_reward_points,reward_expiry_seconds,updated_at)VALUES($1,'IN','test-original-actor-rewards','test-ranking',ARRAY[]::text[],86400,2592000,2592000,120,120,0,0,0,31536000,$2)`, f.tenant, f.now()); e != nil {
		t.Fatal(e)
	}
	if e = f.s.CreatorRewardsReady(ctx); e != nil {
		t.Fatal(e)
	}
	f.policyID = uuid.NewString()
	f.policy = CreatorRewardPolicyInput{Enabled: true, SubscriberConversion: "ACCEPTED_FOLLOW", MinimumViewSeconds: 1, ViewSessionTTLSeconds: 60, RewardExpirySeconds: 259200, CreatorDailyPointsCap: 20, TelemetryRetentionDays: 7, Rules: []CreatorRewardRule{{ID: uuid.NewString(), SourceKind: ContentPost, Metric: MetricLike, UniqueActorThreshold: 2, Points: 10}, {ID: uuid.NewString(), SourceKind: ContentPost, Metric: MetricView, UniqueActorThreshold: 1, Points: 10}, {ID: uuid.NewString(), SourceKind: ContentCreator, Metric: MetricSubscriber, UniqueActorThreshold: 1, Points: 10}}}
	return f
}
func (f *creatorFixture) now() time.Time {
	return time.Unix(0, f.ticks.Load()).UTC().Truncate(time.Microsecond)
}

// A device change is a fresh real session; original authentication source
// facts remain immutable, including first-registration device attribution.
func (f *creatorFixture) onDevice(a Actor, device string) Actor {
	f.t.Helper()
	a.SessionID = "session-" + uuid.NewString()
	a.DeviceReference = device
	if _, e := f.pool.Exec(f.ctx, `INSERT INTO identity.sessions(id,identity_id,tenant_id,country,device_id,device_reference,refresh_expires_at,authenticated_at,last_seen_at)VALUES($1,$2,$3,$4,$5,$6,$7,$8,$8)`, a.SessionID, a.Subject, a.TenantID, a.Country, a.DeviceReference, "private-reference-"+uuid.NewString(), f.now().Add(48*time.Hour), f.now()); e != nil {
		f.t.Fatal(e)
	}
	return a
}
func (f *creatorFixture) publish() {
	f.t.Helper()
	raw, _ := json.Marshal(f.policy)
	e := f.admin.ApplyRewardPolicy(f.ctx, RewardAuthorization{TenantID: f.tenant, Country: "IN", ChangeID: "governed-test-" + uuid.NewString(), RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Synthetic independently governed test"}, SetRewardPolicy, f.policyID, raw)
	if e != nil {
		f.t.Fatal(e)
	}
	f.policy.ExpectedRevision++
}
func (f *creatorFixture) post() Post {
	f.t.Helper()
	p, _, e := f.s.CreatePost(f.creator, "new-post-"+uuid.NewString(), CreatePostRequest{Body: "Synthetic published test post"})
	if e != nil {
		f.t.Fatal(e)
	}
	return p
}
func (f *creatorFixture) like(a Actor, p Post) {
	f.t.Helper()
	fresh, e := f.s.Post(a, p.ID)
	if e != nil {
		f.t.Fatal(e)
	}
	if _, _, e = f.s.SetLike(a, "like-key-"+uuid.NewString(), p.ID, fresh.Revision, true); e != nil {
		f.t.Fatal(e)
	}
}
func (f *creatorFixture) drain() {
	f.t.Helper()
	if _, e := f.pool.Exec(f.ctx, `UPDATE social.creator_reward_claims SET next_attempt_at=clock_timestamp()-interval '1 second',lease_until=NULL WHERE tenant_id=$1 AND state IN('PENDING','WAITING_BUDGET')`, f.tenant); e != nil {
		f.t.Fatal(e)
	}
	if _, e := f.s.ProcessCreatorRewards(f.ctx, 100); e != nil {
		f.t.Fatal(e)
	}
}
func (f *creatorFixture) balance() int64 {
	f.t.Helper()
	a, e := f.wallet.Account(wallet.Scope{TenantID: f.tenant, Country: "IN", CustomerID: f.creator.Subject})
	if e != nil {
		f.t.Fatal(e)
	}
	return a.Balance
}

func TestPostgresCreatorRewardsRequireCanonicalEventsConsentBudgetAndRecovery(t *testing.T) {
	f := newCreatorFixture(t)
	t.Run("unconfigured-is-off", func(t *testing.T) {
		out, e := f.s.CreatorEligibility(f.ctx, f.creator)
		if e != nil || out.Available || out.Eligible {
			t.Fatalf("unconfigured %+v %v", out, e)
		}
	})
	f.publish()
	if _, _, e := f.s.EnrollCreatorRewards(f.ctx, f.creator, "enroll-creator-command", 0, true); e != nil {
		t.Fatal(e)
	}
	p := f.post()
	t.Run("self-and-unverified-device-cannot-qualify", func(t *testing.T) {
		f.like(f.creator, p)
		a := f.actors[6]
		a.DeviceReference = "invented-device"
		f.like(a, p)
		var n int
		if e := f.pool.QueryRow(f.ctx, `SELECT count(*)FROM social.verified_interaction_events WHERE tenant_id=$1`, f.tenant).Scan(&n); e != nil || n != 0 {
			t.Fatalf("events %d %v", n, e)
		}
	})
	f.like(f.actors[1], p)
	f.like(f.actors[2], p)
	t.Run("single-canonical-threshold-and-wallet-credit", func(t *testing.T) {
		f.drain()
		if got := f.balance(); got != 10 {
			t.Fatalf("balance %d", got)
		}
		f.drain()
		if f.balance() != 10 {
			t.Fatal("duplicate credit")
		}
	})
	t.Run("qualified-view-ordered-encrypted-contiguous-evidence", func(t *testing.T) {
		a := f.actors[3]
		session, _, e := f.s.StartQualifiedView(f.ctx, a, "start-qualified-view", ContentPost, p.ID)
		if e != nil {
			t.Fatal(e)
		}
		other := a
		other.SessionID = f.actors[4].SessionID
		if _, e = f.s.PulseQualifiedView(f.ctx, other, "bad-session-pulse", session.ID, ViewPulse{Token: session.Token, Sequence: 1, Foreground: true}); !errors.Is(e, ErrConflict) {
			t.Fatalf("token scope %v", e)
		}
		baseline, e := f.s.PulseQualifiedView(f.ctx, a, "baseline-view-pulse", session.ID, ViewPulse{Token: session.Token, Sequence: 1, Foreground: true})
		if e != nil {
			t.Fatal(e)
		}
		f.ticks.Store(time.Now().Add(2 * time.Second).UnixNano())
		out, e := f.s.PulseQualifiedView(f.ctx, a, "actual-view-pulse", session.ID, ViewPulse{Token: baseline.Session.Token, Sequence: 2, Foreground: true})
		if e != nil || !out.Qualified {
			t.Fatalf("view %+v %v", out, e)
		}
		replay, e := f.s.PulseQualifiedView(f.ctx, a, "actual-view-pulse", session.ID, ViewPulse{Token: baseline.Session.Token, Sequence: 2, Foreground: true})
		if e != nil || !replay.Replayed {
			t.Fatalf("replay %+v %v", replay, e)
		}
		f.drain()
		if f.balance() != 20 {
			t.Fatalf("view balance %d", f.balance())
		}
	})
	t.Run("accepted-follow-policy-explicit-and-budget-reserved", func(t *testing.T) {
		a := f.actors[4]
		follow, _, e := f.s.Follow(a, "canonical-follow-command", f.creator.Subject)
		if e != nil || follow.Status != "ACCEPTED" {
			t.Fatalf("follow %+v %v", follow, e)
		}
		f.drain()
		if f.balance() != 20 {
			t.Fatal("creator day cap exceeded")
		}
		var waiting int
		if e = f.pool.QueryRow(f.ctx, `SELECT count(*)FROM social.creator_reward_claims WHERE tenant_id=$1 AND state='WAITING_BUDGET'`, f.tenant).Scan(&waiting); e != nil || waiting != 1 {
			t.Fatalf("waiting %d %v", waiting, e)
		}
	})
	t.Run("privacy-revocation-before-actual-wallet-credit", func(t *testing.T) {
		f.ticks.Add(int64(24 * time.Hour))
		if _, e := f.pool.Exec(f.ctx, `UPDATE identity.sessions SET revoked_at=$2 WHERE id=$1`, f.actors[4].SessionID, f.now()); e != nil {
			t.Fatal(e)
		}
		f.drain()
		if f.balance() != 20 {
			t.Fatal("revoked viewer funded creator")
		}
	})
	t.Run("history-is-private-bounded-and-source-safe", func(t *testing.T) {
		page, e := f.s.CreatorRewardHistory(f.ctx, f.creator, "", 1)
		if e != nil || len(page.Items) != 1 || !page.HasMore {
			t.Fatalf("history %+v %v", page, e)
		}
		raw, _ := json.Marshal(page)
		for _, private := range []string{f.creator.DeviceReference, f.creator.SessionID, "device_ciphertext", "proof", "qualified_event_ids"} {
			if strings.Contains(string(raw), private) {
				t.Fatal("private evidence leaked")
			}
		}
	})
}

func TestPostgresCreatorRewardsSerializeDistinctDevicesAndExpiredLostAck(t *testing.T) {
	f := newCreatorFixture(t)
	f.policy.CreatorDailyPointsCap = 100
	f.policy.Rules = []CreatorRewardRule{{ID: uuid.NewString(), SourceKind: ContentPost, Metric: MetricLike, UniqueActorThreshold: 1, Points: 10}}
	f.publish()
	if _, _, e := f.s.EnrollCreatorRewards(f.ctx, f.creator, "enroll-original-device", 0, true); e != nil {
		t.Fatal(e)
	}
	p := f.post()
	a := f.actors[1]
	b := f.actors[2]
	// A genuine second account sharing the same authenticated device cannot be
	// counted as a distinct device, despite two valid canonical likes.
	b = f.onDevice(b, a.DeviceReference)
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, actor := range []Actor{a, b} {
		wg.Add(1)
		go func(actor Actor) {
			defer wg.Done()
			_, _, e := f.s.SharePost(actor, "concurrent-share-"+uuid.NewString(), p.ID, ShareRequest{Channel: "LINK"})
			errs <- e
		}(actor)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		if e != nil {
			t.Fatal(e)
		}
	}
	var events int
	if e := f.pool.QueryRow(f.ctx, `SELECT count(*)FROM social.verified_interaction_events WHERE tenant_id=$1 AND metric='SHARE'`, f.tenant).Scan(&events); e != nil || events != 1 {
		t.Fatalf("distinct-device events %d %v", events, e)
	}
	f.like(a, p)
	// Emulate a process crash after the real wallet commit and before social ACK.
	var id string
	if e := f.pool.QueryRow(f.ctx, `SELECT id::text FROM social.creator_reward_claims WHERE tenant_id=$1`, f.tenant).Scan(&id); e != nil {
		t.Fatal(e)
	}
	lease := uuid.NewString()
	if _, e := f.pool.Exec(f.ctx, `UPDATE social.creator_reward_claims SET lease_owner=$2,lease_until=clock_timestamp()+interval '1 minute' WHERE id=$1`, id, lease); e != nil {
		t.Fatal(e)
	}
	ready, e := f.s.reserveCreatorClaim(f.ctx, id, lease)
	if e != nil || !ready {
		t.Fatalf("reserve %v %v", ready, e)
	}
	var event string
	var expires time.Time
	if e = f.pool.QueryRow(f.ctx, `SELECT reward_event_id::text,expires_at FROM social.creator_reward_claims WHERE id=$1`, id).Scan(&event, &expires); e != nil {
		t.Fatal(e)
	}
	entry, _, e := f.wallet.RewardCreatorThreshold(wallet.Scope{TenantID: f.tenant, Country: "IN", CustomerID: f.creator.Subject}, "social-reward-"+event, "social-creator:"+id, f.creator.DeviceReference, 10, expires)
	if e != nil || entry.ID == "" {
		t.Fatalf("actual wallet append %+v %v", entry, e)
	}
	var atomicState, atomicReceipt string
	if e = f.pool.QueryRow(f.ctx, `SELECT state,wallet_entry_id::text FROM social.creator_reward_claims WHERE id=$1`, id).Scan(&atomicState, &atomicReceipt); e != nil || atomicState != "APPLIED" || atomicReceipt != entry.ID {
		t.Fatalf("credit and claim not atomic %s %s %v", atomicState, atomicReceipt, e)
	}
	f.ticks.Add(int64(73 * time.Hour))
	f.drain()
	var state, receipt string
	if e = f.pool.QueryRow(f.ctx, `SELECT state,wallet_entry_id::text FROM social.creator_reward_claims WHERE id=$1`, id).Scan(&state, &receipt); e != nil || state != "APPLIED" || receipt != entry.ID {
		t.Fatalf("expired lost ACK %s %s %v", state, receipt, e)
	}
	var n int
	if e = f.pool.QueryRow(f.ctx, `SELECT count(*)FROM wallet.ledger_entries WHERE tenant_id=$1 AND entry_type='CREDIT'`, f.tenant).Scan(&n); e != nil || n != 1 {
		t.Fatalf("credit count %d %v", n, e)
	}
}

func TestPostgresCreatorRewardsAtomicQuotaOutagePrivacyAndLockWait(t *testing.T) {
	f := newCreatorFixture(t)
	f.policy.CreatorDailyPointsCap = 10
	f.policy.Rules = []CreatorRewardRule{{ID: uuid.NewString(), SourceKind: ContentPost, Metric: MetricLike, UniqueActorThreshold: 1, Points: 10}}
	f.publish()
	if _, _, e := f.s.EnrollCreatorRewards(f.ctx, f.creator, "enroll-quota-test", 0, true); e != nil {
		t.Fatal(e)
	}
	first, second := f.post(), f.post()
	f.like(f.actors[1], first)
	f.like(f.actors[2], second)
	if _, e := f.pool.Exec(f.ctx, `UPDATE social.creator_reward_claims SET next_attempt_at=clock_timestamp()-interval '1 second' WHERE tenant_id=$1`, f.tenant); e != nil {
		t.Fatal(e)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _, e := f.s.ProcessCreatorRewards(f.ctx, 1); errs <- e }()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		if e != nil {
			t.Fatal(e)
		}
	}
	if f.balance() != 10 {
		t.Fatalf("concurrent cap %d", f.balance())
	}
	var applied, waiting int
	if e := f.pool.QueryRow(f.ctx, `SELECT count(*)FILTER(WHERE state='APPLIED'),count(*)FILTER(WHERE state='WAITING_BUDGET')FROM social.creator_reward_claims WHERE tenant_id=$1`, f.tenant).Scan(&applied, &waiting); e != nil || applied != 1 || waiting != 1 {
		t.Fatalf("quota %d %d %v", applied, waiting, e)
	}
	// Raise only the prospective creator cap; stable rule terms cannot change.
	f.policy.CreatorDailyPointsCap = 100
	f.publish()
	f.ticks.Add(int64(24 * time.Hour))
	if _, e := f.pool.Exec(f.ctx, `REVOKE SELECT ON wallet.ledger_entries FROM planext4u_wallet_runtime`); e != nil {
		t.Fatal(e)
	}
	_, workErr := f.s.ProcessCreatorRewards(f.ctx, 1)
	// Waiting budget is next day wall-clock based; explicitly schedule recovery.
	if _, e := f.pool.Exec(f.ctx, `UPDATE social.creator_reward_claims SET next_attempt_at=clock_timestamp()-interval '1 second' WHERE tenant_id=$1 AND state='WAITING_BUDGET'`, f.tenant); e != nil {
		t.Fatal(e)
	}
	_, workErr = f.s.ProcessCreatorRewards(f.ctx, 1)
	if _, e := f.pool.Exec(f.ctx, `GRANT SELECT ON wallet.ledger_entries TO planext4u_wallet_runtime`); e != nil {
		t.Fatal(e)
	}
	if workErr == nil {
		t.Fatal("wallet dependency outage hidden as no credit")
	}
	var claim, viewer string
	var state string
	if e := f.pool.QueryRow(f.ctx, `SELECT c.id::text,c.state,e.actor_id::text FROM social.creator_reward_claims c JOIN social.verified_interaction_events e ON e.source_id=c.source_id WHERE c.tenant_id=$1 AND c.state='PENDING'`, f.tenant).Scan(&claim, &state, &viewer); e != nil {
		t.Fatal(e)
	}
	if _, e := f.pool.Exec(f.ctx, `INSERT INTO identity.consent_evidence(evidence_id,identity_id,purpose,granted,policy_version,recorded_at,version)VALUES($1,$2,'ANALYTICS',false,'revoked-synthetic',$3,2)`, uuid.NewString(), viewer, f.now()); e != nil {
		t.Fatal(e)
	}
	f.drain()
	if f.balance() != 10 {
		t.Fatal("revoked viewer created additional credit")
	}
	// Creator proof is immutable to the actual restricted social role.
	if _, e := f.sp.Exec(f.ctx, `UPDATE social.creator_reward_claims SET proof='{}' WHERE id=$1`, claim); e == nil {
		t.Fatal("runtime rewrote approved qualification proof")
	}
	// New valid threshold at current published revision, bypassing no original rule.
	third := f.post()
	f.like(f.actors[3], third)
	var id string
	if e := f.pool.QueryRow(f.ctx, `SELECT id::text FROM social.creator_reward_claims WHERE source_id=$1`, third.ID).Scan(&id); e != nil {
		t.Fatal(e)
	}
	lease := uuid.NewString()
	if _, e := f.pool.Exec(f.ctx, `UPDATE social.creator_reward_claims SET lease_owner=$2 WHERE id=$1`, id, lease); e != nil {
		t.Fatal(e)
	}
	ready, e := f.s.reserveCreatorClaim(f.ctx, id, lease)
	if e != nil || !ready {
		t.Fatalf("reserve %v %v", ready, e)
	}
	var event string
	var expiry time.Time
	if e = f.pool.QueryRow(f.ctx, `SELECT reward_event_id::text,expires_at FROM social.creator_reward_claims WHERE id=$1`, id).Scan(&event, &expiry); e != nil {
		t.Fatal(e)
	}
	lock, e := f.pool.Begin(f.ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer lock.Rollback(f.ctx)
	if _, e = lock.Exec(f.ctx, `SELECT 1 FROM wallet.accounts WHERE tenant_id=$1 AND country='IN'AND customer_identity_id=$2 FOR UPDATE`, f.tenant, f.creator.Subject); e != nil {
		t.Fatal(e)
	}
	result := make(chan error, 1)
	go func() {
		_, _, e := f.wallet.RewardCreatorThreshold(wallet.Scope{TenantID: f.tenant, Country: "IN", CustomerID: f.creator.Subject}, "social-reward-"+event, "social-creator:"+id, f.creator.DeviceReference, 10, expiry)
		result <- e
	}()
	// Verify the real account wait rather than sleeping past an assumed lock.
	deadline := time.Now().Add(3 * time.Second)
	blocked := false
	for time.Now().Before(deadline) {
		if e = f.pool.QueryRow(f.ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database()AND wait_event_type='Lock'AND query LIKE '%wallet.accounts%')`).Scan(&blocked); e != nil {
			t.Fatal(e)
		}
		if blocked {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !blocked {
		t.Fatal("wallet account lock wait not observed")
	}
	f.ticks.Store(expiry.Add(time.Second).UnixNano())
	if e = lock.Commit(f.ctx); e != nil {
		t.Fatal(e)
	}
	select {
	case e = <-result:
		if !errors.Is(e, wallet.ErrInvalidRequest) {
			t.Fatalf("late first credit %v", e)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("late credit hung")
	}
	var credits int
	if e = f.pool.QueryRow(f.ctx, `SELECT count(*)FROM wallet.ledger_entries WHERE tenant_id=$1 AND entry_type='CREDIT'`, f.tenant).Scan(&credits); e != nil || credits != 1 {
		t.Fatalf("expired first credit count %d %v", credits, e)
	}
}

func TestPostgresCreatorPolicyAdminReadinessAndGrantOutage(t *testing.T) {
	f := newCreatorFixture(t)
	admin, e := NewPostgresService(f.ap, f.now, nil)
	if e != nil {
		t.Fatal(e)
	}
	if e = admin.CreatorPolicyReady(f.ctx); !errors.Is(e, ErrRewardsUnavailable) {
		t.Fatalf("missing explicit actual wallet limits %v", e)
	}
	if e = admin.SetCreatorPolicyLimits(wallet.RewardPolicy{DailyDeviceCap: 1000}); e != nil {
		t.Fatal(e)
	}
	if e = admin.CreatorPolicyReady(f.ctx); e != nil {
		t.Fatal(e)
	}
	raw, _ := json.Marshal(f.policy)
	if _, e = admin.PreviewRewardPolicy(f.ctx, f.tenant, "IN", f.policyID, raw); e != nil {
		t.Fatal(e)
	}
	if _, e = f.pool.Exec(f.ctx, `REVOKE SELECT ON configuration.social_reward_policy_heads FROM planext4u_admin_runtime`); e != nil {
		t.Fatal(e)
	}
	unavailable := admin.CreatorPolicyReady(f.ctx)
	if _, e = f.pool.Exec(f.ctx, `GRANT SELECT ON configuration.social_reward_policy_heads TO planext4u_admin_runtime`); e != nil {
		t.Fatal(e)
	}
	if unavailable == nil {
		t.Fatal("admin readiness hid actual source privilege outage")
	}
	if e = admin.CreatorPolicyReady(f.ctx); e != nil {
		t.Fatal(e)
	}
	if _, e = f.pool.Exec(f.ctx, `REVOKE UPDATE(revision) ON configuration.social_reward_policy_heads FROM planext4u_admin_runtime`); e != nil {
		t.Fatal(e)
	}
	unavailable = admin.CreatorPolicyReady(f.ctx)
	if _, e = f.pool.Exec(f.ctx, `GRANT UPDATE(revision) ON configuration.social_reward_policy_heads TO planext4u_admin_runtime`); e != nil {
		t.Fatal(e)
	}
	if unavailable == nil {
		t.Fatal("read-only admin could publish through ready gate")
	}
	f.admin = admin
	f.publish()
	workspace, e := admin.CreatorPolicyWorkspace(f.ctx, f.tenant, "IN")
	if e != nil || len(workspace.Policies) != 1 || workspace.Policies[0].Revision != 1 {
		t.Fatalf("workspace %+v %v", workspace, e)
	}
}

func TestPostgresCreatorAuthorityPrivilegesRetentionAndRollback(t *testing.T) {
	f := newCreatorFixture(t)
	root := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if root == "" {
		root = "../../migrations"
	}
	tx, e := f.pool.Begin(f.ctx)
	if e != nil {
		t.Fatal(e)
	}
	for _, name := range []string{"social/000011_verified_telemetry_creator_rewards.down.sql", "wallet/000010_creator_reward_credit_authority.down.sql", "media/000008_social_reward_media_authority.down.sql", "identity/000013_telemetry_privacy_authority.down.sql", "configuration/000014_social_creator_rewards.down.sql", "configuration/000014_social_creator_rewards.up.sql", "identity/000013_telemetry_privacy_authority.up.sql", "media/000008_social_reward_media_authority.up.sql", "wallet/000010_creator_reward_credit_authority.up.sql", "social/000011_verified_telemetry_creator_rewards.up.sql"} {
		raw, e := os.ReadFile(root + "/" + name)
		if e != nil {
			t.Fatal(e)
		}
		if _, e = tx.Exec(f.ctx, string(raw)); e != nil {
			tx.Rollback(f.ctx)
			t.Fatalf("paired empty rollback %s: %v", name, e)
		}
	}
	if e = tx.Rollback(f.ctx); e != nil {
		t.Fatal(e)
	}
	if _, e = f.sp.Exec(f.ctx, `SELECT * FROM wallet.social_creator_credit_receipts LIMIT 1`); e == nil {
		t.Fatal("social runtime obtained private wallet receipts")
	}
	if _, e = f.ap.Exec(f.ctx, `SELECT * FROM wallet.social_creator_credit_receipts LIMIT 1`); e == nil {
		t.Fatal("admin obtained creator private wallet receipts")
	}
	if _, e = f.sp.Exec(f.ctx, `SELECT social.complete_creator_award('','','','','','')`); e == nil {
		t.Fatal("social runtime can manufacture wallet acknowledgement")
	}
	f.policy.Rules = []CreatorRewardRule{{ID: uuid.NewString(), SourceKind: ContentPost, Metric: MetricLike, UniqueActorThreshold: 1, Points: 10}}
	f.publish()
	if _, _, e = f.s.EnrollCreatorRewards(f.ctx, f.creator, "retention-enroll-command", 0, true); e != nil {
		t.Fatal(e)
	}
	p := f.post()
	f.like(f.actors[1], p)
	follow, _, e := f.s.Follow(f.actors[2], "retention-follow-command", f.creator.Subject)
	if e != nil {
		t.Fatal(e)
	}
	// No plain original device occurs in the new durable follow or enrollment.
	var enrollmentRaw, followRaw []byte
	if e = f.pool.QueryRow(f.ctx, `SELECT to_jsonb(e) FROM social.creator_reward_enrollments e WHERE e.tenant_id=$1`, f.tenant).Scan(&enrollmentRaw); e != nil {
		t.Fatal(e)
	}
	if e = f.pool.QueryRow(f.ctx, `SELECT to_jsonb(f) FROM social.follows f WHERE f.id=$1`, follow.ID).Scan(&followRaw); e != nil {
		t.Fatal(e)
	}
	if strings.Contains(string(enrollmentRaw), f.creator.DeviceReference) || strings.Contains(string(followRaw), f.actors[2].DeviceReference) {
		t.Fatal("plain reward device context persisted")
	}
	if _, e = f.pool.Exec(f.ctx, `UPDATE social.creator_reward_enrollments SET retain_until=clock_timestamp()-interval '1 day' WHERE tenant_id=$1`, f.tenant); e != nil {
		t.Fatal(e)
	}
	if _, e = f.pool.Exec(f.ctx, `UPDATE social.verified_interaction_events SET retain_until=clock_timestamp()-interval '1 day' WHERE tenant_id=$1`, f.tenant); e != nil {
		t.Fatal(e)
	}
	if _, e = f.pool.Exec(f.ctx, `UPDATE social.follows SET requester_device_retain_until=clock_timestamp()-interval '1 day' WHERE id=$1`, follow.ID); e != nil {
		t.Fatal(e)
	}
	if _, e = f.s.PurgeCreatorTelemetry(f.ctx, 100); e != nil {
		t.Fatal(e)
	}
	var pendingCipher, followCipher bool
	var n int
	if e = f.pool.QueryRow(f.ctx, `SELECT device_ciphertext IS NOT NULL FROM social.creator_reward_enrollments WHERE tenant_id=$1`, f.tenant).Scan(&pendingCipher); e != nil || !pendingCipher {
		t.Fatalf("unknown outcome recovery context erased %v %v", pendingCipher, e)
	}
	if e = f.pool.QueryRow(f.ctx, `SELECT requester_device_ciphertext IS NOT NULL FROM social.follows WHERE id=$1`, follow.ID).Scan(&followCipher); e != nil || followCipher {
		t.Fatalf("expired follow context retained %v %v", followCipher, e)
	}
	if e = f.pool.QueryRow(f.ctx, `SELECT count(*)FROM social.verified_interaction_events WHERE tenant_id=$1`, f.tenant).Scan(&n); e != nil || n != 0 {
		t.Fatalf("expired telemetry %d %v", n, e)
	}
	f.ticks.Add(int64(8 * 24 * time.Hour))
	f.drain()
	if _, e = f.s.PurgeCreatorTelemetry(f.ctx, 100); e != nil {
		t.Fatal(e)
	}
	if e = f.pool.QueryRow(f.ctx, `SELECT device_ciphertext IS NOT NULL FROM social.creator_reward_enrollments WHERE tenant_id=$1`, f.tenant).Scan(&pendingCipher); e != nil || pendingCipher {
		t.Fatalf("terminal encrypted context retained %v %v", pendingCipher, e)
	}
	var credits int
	if e = f.pool.QueryRow(f.ctx, `SELECT count(*)FROM wallet.ledger_entries WHERE tenant_id=$1 AND entry_type='CREDIT'`, f.tenant).Scan(&credits); e != nil || credits != 0 {
		t.Fatalf("expired retained evidence minted %d %v", credits, e)
	}
}

func TestPostgresCreatorViewSupersessionPreservesReceiptsAndScopedQualifiedProof(t *testing.T) {
	f := newCreatorFixture(t)
	f.publish()
	if _, _, e := f.s.EnrollCreatorRewards(f.ctx, f.creator, "supersession-enroll", 0, true); e != nil {
		t.Fatal(e)
	}
	first, second := f.post(), f.post()
	a := f.actors[1]
	old, _, e := f.s.StartQualifiedView(f.ctx, a, "first-original-session", ContentPost, first.ID)
	if e != nil {
		t.Fatal(e)
	}
	if _, _, e = f.s.StartQualifiedView(f.ctx, a, "unavailable-new-session", ContentPost, uuid.NewString()); !errors.Is(e, ErrNotFound) {
		t.Fatalf("unavailable source %v", e)
	}
	var state string
	if e = f.pool.QueryRow(f.ctx, `SELECT state FROM social.qualified_view_sessions WHERE id=$1`, old.ID).Scan(&state); e != nil || state != "OPEN" {
		t.Fatalf("invalid source revoked prior session %s %v", state, e)
	}
	next, _, e := f.s.StartQualifiedView(f.ctx, a, "second-current-session", ContentPost, second.ID)
	if e != nil {
		t.Fatal(e)
	}
	replay, replayed, e := f.s.StartQualifiedView(f.ctx, a, "first-original-session", ContentPost, first.ID)
	if e != nil || !replayed || replay.Token != old.Token || !replay.ExpiresAt.Equal(old.ExpiresAt) {
		t.Fatalf("old exact receipt was changed %+v %v %v", replay, replayed, e)
	}
	if _, e = f.s.PulseQualifiedView(f.ctx, a, "revoked-old-pulse", old.ID, ViewPulse{Token: old.Token, Sequence: 1, Foreground: true}); !errors.Is(e, ErrConflict) {
		t.Fatalf("superseded capability resumed %v", e)
	}
	baseline, e := f.s.PulseQualifiedView(f.ctx, a, "current-baseline-pulse", next.ID, ViewPulse{Token: next.Token, Sequence: 1, Foreground: true})
	if e != nil {
		t.Fatal(e)
	}
	f.ticks.Store(time.Now().Add(2 * time.Second).UnixNano())
	qualified, e := f.s.PulseQualifiedView(f.ctx, a, "current-qualified-pulse", next.ID, ViewPulse{Token: baseline.Session.Token, Sequence: 2, Foreground: true})
	if e != nil || !qualified.Qualified {
		t.Fatalf("current qualification %+v %v", qualified, e)
	}
	// Concurrent starts serialize to one OPEN session; neither can change the
	// already QUALIFIED receipt used by immutable threshold proof.
	type result struct {
		value QualifiedViewSession
		err   error
	}
	results := make(chan result, 2)
	var wg sync.WaitGroup
	for _, p := range []Post{first, second} {
		wg.Add(1)
		go func(p Post) {
			defer wg.Done()
			v, _, e := f.s.StartQualifiedView(f.ctx, a, "parallel-session-"+uuid.NewString(), ContentPost, p.ID)
			results <- result{v, e}
		}(p)
	}
	wg.Wait()
	close(results)
	for r := range results {
		if r.err != nil {
			t.Fatal(r.err)
		}
	}
	var opens, proofs int
	if e = f.pool.QueryRow(f.ctx, `SELECT count(*)FILTER(WHERE state='OPEN'),count(*)FILTER(WHERE id=$2 AND state='QUALIFIED')FROM social.qualified_view_sessions WHERE tenant_id=$1`, f.tenant, next.ID).Scan(&opens, &proofs); e != nil || opens != 1 || proofs != 1 {
		t.Fatalf("open/proof %d %d %v", opens, proofs, e)
	}
	// Exact live session/device ownership, rather than an actor-supplied device
	// hash, is required before another account can supersede device evidence.
	b := f.actors[2]
	b.DeviceReference = a.DeviceReference
	if _, _, e = f.s.StartQualifiedView(f.ctx, b, "wrong-device-account", ContentPost, first.ID); !errors.Is(e, ErrForbidden) {
		t.Fatalf("invented cross-account device %v", e)
	}
	b = f.onDevice(b, a.DeviceReference)
	if _, _, e = f.s.StartQualifiedView(f.ctx, b, "actual-shared-device", ContentPost, first.ID); e != nil {
		t.Fatal(e)
	}
	if e = f.pool.QueryRow(f.ctx, `SELECT count(*)FROM social.qualified_view_sessions WHERE tenant_id=$1 AND device_hash=$2 AND state='OPEN'`, f.tenant, deviceFingerprint(a.DeviceReference)).Scan(&opens); e != nil || opens != 1 {
		t.Fatalf("cross-account device concurrency %d %v", opens, e)
	}
	country := a
	country.Country = "NG"
	if _, _, e = f.s.StartQualifiedView(f.ctx, country, "foreign-country-view", ContentPost, first.ID); !errors.Is(e, ErrForbidden) {
		t.Fatalf("foreign session country %v", e)
	}
	tenant := a
	tenant.TenantID = uuid.NewString()
	if _, _, e = f.s.StartQualifiedView(f.ctx, tenant, "foreign-tenant-view", ContentPost, first.ID); !errors.Is(e, ErrForbidden) {
		t.Fatalf("foreign tenant %v", e)
	}
	f.drain()
	if f.balance() != 10 {
		t.Fatalf("qualified proof erased by navigation %d", f.balance())
	}
}
