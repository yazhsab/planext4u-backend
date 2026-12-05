//go:build integration

package adminops_test

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/adminpolicy"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/onboardingreward"
	"github.com/yazhsab/planext4u-backend/internal/social"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

func TestPostgresRewardPoliciesRequireCurrentIndependentApprovalAndNeverCreditOnPublish(t *testing.T) {
	dsn := os.Getenv("REWARD_POLICY_ADMIN_DATABASE_TEST_URL")
	if dsn == "" {
		t.Skip("REWARD_POLICY_ADMIN_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	owner, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	root := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if root == "" {
		root = "../../migrations"
	}
	all, err := migrations.Discover(root)
	if err != nil {
		t.Fatal(err)
	}
	c, err := owner.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	runner, _ := migrations.NewRunner(c.Conn())
	err = runner.Up(ctx, all, "all")
	c.Release()
	if err != nil {
		t.Fatal(err)
	}
	config := owner.Config().Copy()
	config.MaxConns = 1
	config.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, e := c.Exec(ctx, "SET ROLE planext4u_admin_runtime")
		return e
	}
	runtime, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	now := time.Now().UTC()
	clock := func() time.Time { return now }
	live, _ := adminpolicy.NewService(runtime, clock)
	fallback, _ := adminops.NewPostgresDomainExecutor(runtime, clock)
	policyExecutor, _ := adminpolicy.NewExecutor(live, fallback)
	registration, _ := onboardingreward.NewPolicyService(runtime, clock)
	creator, _ := social.NewPostgresService(runtime, clock, nil)
	if err := creator.SetCreatorPolicyLimits(wallet.RewardPolicy{DailyDeviceCap: 100}); err != nil {
		t.Fatal(err)
	}
	executor, _ := adminops.NewRewardPoliciesExecutor(registration, creator, policyExecutor, clock)
	ops, _ := adminops.NewPostgresService(runtime, clock, executor)
	ops.SetAuthorizer(live)
	tenant := uuid.NewString()
	actor := func() adminops.Principal {
		roles := []string{adminpolicy.SuperAdmin}
		return adminops.Principal{TenantID: tenant, Country: "IN", SubjectID: uuid.NewString(), Roles: roles, Capabilities: adminpolicy.DefaultAccess(roles, false).Capabilities, AuthMethods: []string{"webauthn"}, AuthenticatedAt: now}
	}
	requester, reviewer, alternate := actor(), actor(), actor()
	commands := []adminops.Command{
		{Domain: adminops.DomainPolicy, Action: onboardingreward.PublishPolicy, TargetID: uuid.NewString(), Reason: "Verify independently approved optional registration rewards", CorrelationID: uuid.NewString(), Payload: map[string]any{"expected_revision": 0, "version": "synthetic-test-only", "active": false, "welcome_points": 0, "referral_sender_points": 0, "referral_recipient_points": 0, "welcome_expiry_seconds": 0, "referral_expiry_seconds": 0, "welcome_device_account_limit": 0, "require_distinct_referral_device": true}},
		{Domain: adminops.DomainPolicy, Action: social.SetRewardPolicy, TargetID: uuid.NewString(), Reason: "Verify independently approved optional creator reward rules", CorrelationID: uuid.NewString(), Payload: map[string]any{"expected_revision": 0, "enabled": false, "minimum_view_seconds": 1, "view_session_ttl_seconds": 60, "reward_expiry_seconds": 86400, "creator_daily_points_cap": 100, "telemetry_retention_days": 7, "rules": []any{}}},
	}
	for index, command := range commands {
		t.Run(command.Action, func(t *testing.T) {
			var wg sync.WaitGroup
			changes, failures := make(chan adminops.Change, 8), make(chan error, 8)
			for range 8 {
				wg.Add(1)
				go func() { defer wg.Done(); change, e := ops.Submit(requester, command); changes <- change; failures <- e }()
			}
			wg.Wait()
			close(changes)
			close(failures)
			for e := range failures {
				if e != nil {
					t.Fatal("duplicate proposal failed", e)
				}
			}
			var pending adminops.Change
			for change := range changes {
				if pending.ID != "" && pending.ID != change.ID {
					t.Fatal("duplicate proposal created another command")
				}
				pending = change
			}
			if pending.Status != adminops.StatusPending || pending.Risk != adminops.RiskHigh {
				t.Fatal("reward policy did not require approval", pending)
			}
			var count int
			if e := owner.QueryRow(ctx, `SELECT(SELECT count(*)FROM configuration.registration_reward_policies WHERE tenant_id=$1)+(SELECT count(*)FROM configuration.social_reward_policies WHERE tenant_id=$1)`, tenant).Scan(&count); e != nil || count != index {
				t.Fatal("proposal changed published authority", count, e)
			}
			if _, e := ops.Approve(requester, pending.ID, pending.Revision); !errors.Is(e, adminops.ErrFourEyesRequired) {
				t.Fatal("self approval", e)
			}
			stale := alternate
			stale.AuthenticatedAt = now.Add(-10 * time.Minute)
			if _, e := ops.Approve(stale, pending.ID, pending.Revision); !errors.Is(e, adminops.ErrFreshMFARequired) {
				t.Fatal("stale MFA", e)
			}
			wrong := alternate
			wrong.Country = "NG"
			if _, e := ops.Approve(wrong, pending.ID, pending.Revision); !errors.Is(e, adminops.ErrChangeNotFound) {
				t.Fatal("cross-country approval", e)
			}
			if index == 0 {
				binding := adminops.Command{Domain: adminops.DomainPolicy, Action: adminpolicy.SetAdminRoles, TargetID: reviewer.SubjectID, Reason: "Revoke reviewer reward publication before actual dispatch", CorrelationID: uuid.NewString(), Payload: map[string]any{"subject_id": reviewer.SubjectID, "roles": []string{adminpolicy.Viewer}, "expected_revision": 0}}
				change, e := ops.Submit(requester, binding)
				if e != nil {
					t.Fatal(e)
				}
				if _, e = ops.Approve(alternate, change.ID, change.Revision); e != nil {
					t.Fatal(e)
				}
			}
			if _, e := ops.Approve(reviewer, pending.ID, pending.Revision); !errors.Is(e, adminops.ErrForbidden) {
				t.Fatal("revoked publisher used old session capability", e)
			}
			// Rehydrate both operations and the live authorizer before final dispatch.
			restarted, _ := adminops.NewPostgresService(runtime, clock, executor)
			restarted.SetAuthorizer(live)
			result, e := restarted.Approve(alternate, pending.ID, pending.Revision)
			if e != nil || result.Status != adminops.StatusExecuted {
				t.Fatal("independent approval after restart", result, e)
			}
			if _, e = restarted.Approve(alternate, pending.ID, pending.Revision); e == nil {
				t.Fatal("duplicate approval accepted")
			}
		})
	}
	var credits int
	if e := owner.QueryRow(ctx, `SELECT count(*)FROM wallet.ledger_entries WHERE tenant_id=$1`, tenant).Scan(&credits); e != nil || credits != 0 {
		t.Fatal("publishing a policy credited a wallet", credits, e)
	}
	view, e := registration.Workspace(ctx, tenant, "IN")
	if e != nil || view.Configured || view.Policy == nil || view.Policy.Revision != 1 {
		t.Fatal("current registration policy", view, e)
	}
	creatorView, e := creator.CreatorPolicyWorkspace(ctx, tenant, "IN")
	if e != nil || len(creatorView.Policies) != 1 || creatorView.Policies[0].Enabled {
		t.Fatal("current creator policy", creatorView, e)
	}
}
