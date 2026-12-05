//go:build integration

package onboardingreward

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
)

func rewardDatabase(t *testing.T) (context.Context, *pgxpool.Pool) {
	t.Helper()
	dsn := os.Getenv("ONBOARDING_REWARD_DATABASE_TEST_URL")
	if dsn == "" {
		t.Skip("ONBOARDING_REWARD_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	t.Cleanup(cancel)
	pool, e := pgxpool.New(ctx, dsn)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(pool.Close)
	path := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if path == "" {
		path = "../../migrations"
	}
	all, e := migrations.Discover(path)
	if e != nil {
		t.Fatal(e)
	}
	c, e := pool.Acquire(ctx)
	if e != nil {
		t.Fatal(e)
	}
	r, _ := migrations.NewRunner(c.Conn())
	e = r.Up(ctx, all, "all")
	c.Release()
	if e != nil {
		t.Fatal(e)
	}
	return ctx, pool
}
func rewardRuntime(t *testing.T, ctx context.Context, root *pgxpool.Pool, role string) *pgxpool.Pool {
	t.Helper()
	cfg := root.Config()
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, e := c.Exec(ctx, "SET ROLE "+pgx.Identifier{role}.Sanitize())
		return e
	}
	p, e := pgxpool.NewWithConfig(ctx, cfg)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(p.Close)
	return p
}
func TestPostgresRegistrationRewardPolicyIsGovernedDisabledByDefaultAndCannotBackdateEnrollment(t *testing.T) {
	ctx, root := rewardDatabase(t)
	testRegistrationPublicationDatabaseClock(t, ctx, root)
	admin := rewardRuntime(t, ctx, root, "planext4u_admin_runtime")
	now := time.Now().UTC().Truncate(time.Microsecond)
	s, _ := NewPolicyService(admin, func() time.Time { return now })
	if e := s.Ready(ctx); e != nil {
		t.Fatal(e)
	}
	tenant := uuid.NewString()
	view, e := s.Workspace(ctx, tenant, "IN")
	if e != nil || view.Configured || view.Policy != nil {
		t.Fatal("unconfigured policy invented rewards", view, e)
	}
	a := Authorization{TenantID: tenant, Country: "IN", ChangeID: uuid.NewString(), RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Independently approved synthetic reward policy"}
	in := PolicyInput{Version: "registration-synthetic-v1", Active: true, WelcomePoints: 10, ReferralSenderPoints: 20, ReferralRecipientPoints: 30, WelcomeExpirySeconds: 86400, ReferralExpirySeconds: 172800, WelcomeDeviceAccountLimit: 1, RequireDistinctReferralDevice: true}
	raw, _ := json.Marshal(in)
	target := uuid.NewString()
	same := a
	same.ApprovedBy = same.RequestedBy
	if e = s.Apply(ctx, same, PublishPolicy, target, raw); !errors.Is(e, ErrForbidden) {
		t.Fatal("requester selfapproved amounts", e)
	}
	past := in
	past.EligibleCreatedFrom = now.Add(-time.Second)
	bad, _ := json.Marshal(past)
	if e = s.Apply(ctx, a, PublishPolicy, target, bad); !errors.Is(e, ErrInvalid) {
		t.Fatal("backdated new enrollment", e)
	}
	var publicationBefore time.Time
	if e = root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&publicationBefore); e != nil {
		t.Fatal(e)
	}
	if e = s.Apply(ctx, a, PublishPolicy, target, raw); e != nil {
		t.Fatal(e)
	}
	if e = s.Apply(ctx, a, PublishPolicy, target, raw); e != nil {
		t.Fatal("same governed command not replayable", e)
	}
	changed := in
	changed.WelcomePoints++
	different, _ := json.Marshal(changed)
	if e = s.Apply(ctx, a, PublishPolicy, target, different); !errors.Is(e, ErrConflict) {
		t.Fatal("mutated replay changed amount", e)
	}
	view, e = s.Workspace(ctx, tenant, "IN")
	if e != nil || !view.Configured || view.Policy.WelcomePoints != 10 || view.Policy.EligibleCreatedFrom.Before(publicationBefore.Truncate(time.Microsecond)) {
		t.Fatal(view, e)
	}
	changed = in
	changed.ExpectedRevision = 1
	changed.Version = "registration-synthetic-v2"
	changed.EligibleCreatedFrom = now.Add(time.Hour)
	different, _ = json.Marshal(changed)
	a.ChangeID = uuid.NewString()
	if e = s.Apply(ctx, a, PublishPolicy, uuid.NewString(), different); !errors.Is(e, ErrConflict) {
		t.Fatal("enrollment cutoff moved", e)
	}
	if _, e = root.Exec(ctx, `UPDATE configuration.registration_reward_heads SET revision=revision+1 WHERE tenant_id=$1 AND country='IN'`, tenant); e != nil {
		t.Fatal(e)
	}
	if _, e = s.Workspace(ctx, tenant, "IN"); !errors.Is(e, ErrUnavailable) {
		t.Fatal("mismatched head metadata silently displayed", e)
	}
	if _, e = root.Exec(ctx, `UPDATE configuration.registration_reward_heads SET revision=revision-1 WHERE tenant_id=$1 AND country='IN'`, tenant); e != nil {
		t.Fatal(e)
	}
	if _, e = root.Exec(ctx, `REVOKE SELECT ON configuration.registration_reward_policies FROM planext4u_admin_runtime`); e != nil {
		t.Fatal(e)
	}
	if e = s.Ready(ctx); e == nil {
		t.Fatal("missing restricted policy read grant passed readiness")
	}
	if _, e = root.Exec(ctx, `GRANT SELECT ON configuration.registration_reward_policies TO planext4u_admin_runtime`); e != nil {
		t.Fatal(e)
	}
	if e = s.Ready(ctx); e != nil {
		t.Fatal("restored policy read grant not ready", e)
	}
	stale, _ := NewPolicyService(admin, func() time.Time { return now.Add(-30 * 24 * time.Hour) })
	var databaseBefore time.Time
	if e = root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&databaseBefore); e != nil {
		t.Fatal(e)
	}
	freshAuth := a
	freshAuth.TenantID = uuid.NewString()
	freshAuth.ChangeID = uuid.NewString()
	freshInput := in
	freshInput.ExpectedRevision = 0
	freshRaw, _ := json.Marshal(freshInput)
	if e = stale.Apply(ctx, freshAuth, PublishPolicy, uuid.NewString(), freshRaw); e != nil {
		t.Fatal(e)
	}
	freshView, e := stale.Workspace(ctx, freshAuth.TenantID, "IN")
	if e != nil || freshView.Policy == nil || freshView.Policy.EligibleCreatedFrom.Before(databaseBefore.Truncate(time.Microsecond)) {
		t.Fatal("stale injected clock backdated enrollment", freshView, e)
	}
	if _, e = admin.Exec(ctx, `UPDATE configuration.registration_reward_policies SET snapshot='{}' WHERE id=$1`, target); e == nil {
		t.Fatal("runtime mutated immutable amount history")
	}
}
func TestPostgresMessagingBooleanAuthorityDoesNotGrantPrivateIdentityData(t *testing.T) {
	ctx, root := rewardDatabase(t)
	social := rewardRuntime(t, ctx, root, "planext4u_social_runtime")
	tenant, subject := uuid.NewString(), uuid.NewString()
	now := time.Now().UTC()
	if _, e := root.Exec(ctx, `INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'fixture',$1,$3)`, subject, tenant, now); e != nil {
		t.Fatal(e)
	}
	allowed := func(region, owner, who string) bool {
		t.Helper()
		var yes bool
		if e := social.QueryRow(ctx, `SELECT identity.social_messaging_allowed($1,$2,$3)`, owner, region, who).Scan(&yes); e != nil {
			t.Fatal(e)
		}
		return yes
	}
	if !allowed("IN", tenant, subject) || allowed("IN", uuid.NewString(), subject) || allowed("bad", tenant, subject) {
		t.Fatal("boolean scope authority mismatch")
	}
	for _, private := range []string{"identity.sessions", "identity.profiles", "identity.registration_reward_session_authority"} {
		var n int
		if e := social.QueryRow(ctx, `SELECT count(*) FROM `+private).Scan(&n); e == nil {
			t.Fatal("private data granted", private)
		}
	}
	id := uuid.NewString()
	if _, e := root.Exec(ctx, `INSERT INTO identity.account_deletion_requests(id,identity_id,status,requested_at,effective_at) VALUES($1,$2,'SCHEDULED',$3,$4)`, id, subject, now.Add(-time.Hour), now.Add(-time.Minute)); e != nil {
		t.Fatal(e)
	}
	if allowed("IN", tenant, subject) {
		t.Fatal("effective deletion still allowed messaging")
	}
	if _, e := root.Exec(ctx, `UPDATE identity.account_deletion_requests SET status='CANCELLED' WHERE id=$1`, id); e != nil {
		t.Fatal(e)
	}
	if !allowed("IN", tenant, subject) {
		t.Fatal("cancelled deletion incorrectly banned messaging")
	}
	if _, e := root.Exec(ctx, `UPDATE identity.identities SET disabled_at=$2 WHERE id=$1`, subject, now); e != nil {
		t.Fatal(e)
	}
	if allowed("IN", tenant, subject) {
		t.Fatal("disabled identity allowed messaging")
	}
}
