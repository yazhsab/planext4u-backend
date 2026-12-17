//go:build integration

package social

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestPersistedConversationParticipantsAndCallScope(t *testing.T) {
	databaseURL := os.Getenv("SOCIAL_DATABASE_TEST_URL")
	if databaseURL == "" {
		t.Skip("SOCIAL_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 75*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err = pool.Exec(ctx, `DROP SCHEMA IF EXISTS social CASCADE`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, done := context.WithTimeout(context.Background(), 5*time.Second)
		defer done()
		_, _ = pool.Exec(cleanup, `DROP SCHEMA IF EXISTS social CASCADE`)
	})
	for _, path := range []string{
		"../../migrations/platform/000006_phase5_roles.up.sql",
		"../../migrations/platform/000008_admin_roles.up.sql",
		"../../migrations/social/000001_social_trust.up.sql",
		"../../migrations/social/000002_engagement_media_messaging.up.sql",
		"../../migrations/social/000003_durable_social_runtime.up.sql",
		"../../migrations/social/000005_ephemeral_privacy_scrub.up.sql",
		"../../migrations/social/000011_message_ephemeral_scope_guard.up.sql",
		"../../migrations/social/000012_message_scope_lock_order.up.sql",
		"../../migrations/social/000013_post_reference_scope_guard.up.sql",
		"../../migrations/social/000014_profile_scope_foreign_keys.up.sql",
	} {
		migration, readErr := os.ReadFile(path)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if _, applyErr := pool.Exec(ctx, string(migration)); applyErr != nil {
			t.Fatalf("apply %s: %v", path, applyErr)
		}
	}
	tenant, otherTenant := uuid.NewString(), uuid.NewString()
	alice, bob, carol, dave, erin := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	now := time.Now().UTC()
	for _, row := range []struct{ id, tenant, handle string }{
		{alice, tenant, "convo_alice"}, {bob, tenant, "convo_bob"},
		{carol, otherTenant, "convo_carol"}, {dave, otherTenant, "convo_dave"},
		{erin, tenant, "convo_erin"},
	} {
		if _, err = pool.Exec(ctx, `INSERT INTO social.profiles
		 (identity_id,tenant_id,country,handle,display_name,created_at,updated_at)
		 VALUES($1,$2,'IN',$3,'Synthetic conversation member',$4,$4)`,
			row.id, row.tenant, row.handle, now); err != nil {
			t.Fatal(err)
		}
	}
	conversationSQL := `INSERT INTO social.conversations
	 (id,tenant_id,country,participant_ids,requested_by_identity_id,status,created_at,updated_at)
	 VALUES($1,$2,'IN',ARRAY[$3::uuid,$4::uuid],$5,'ACCEPTED',$6,$6)`
	historical := uuid.NewString()
	if _, err = pool.Exec(ctx, conversationSQL, historical, tenant, alice, carol, alice, now); err != nil {
		t.Fatal(err)
	}
	guardSQL, err := os.ReadFile("../../migrations/social/000015_conversation_participant_scope.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	upgrade, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = upgrade.Exec(ctx, string(guardSQL)); err == nil {
		t.Fatal("historical foreign participant passed upgrade")
	}
	_ = upgrade.Rollback(ctx)
	if _, err = pool.Exec(ctx, `DELETE FROM social.conversations WHERE id=$1`, historical); err != nil {
		t.Fatal(err)
	}
	upgrade, err = pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = upgrade.Exec(ctx, string(guardSQL)); err != nil {
		_ = upgrade.Rollback(ctx)
		t.Fatalf("install conversation scope: %v", err)
	}
	if err = upgrade.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	attempt := func(query string, args ...any) error {
		tx, beginErr := pool.Begin(ctx)
		if beginErr != nil {
			return beginErr
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, roleErr := tx.Exec(ctx, `SET LOCAL ROLE planext4u_social_runtime`); roleErr != nil {
			return roleErr
		}
		if _, execErr := tx.Exec(ctx, query, args...); execErr != nil {
			return execErr
		}
		return tx.Commit(ctx)
	}
	mustPass := func(name, query string, args ...any) {
		t.Helper()
		if failure := attempt(query, args...); failure != nil {
			t.Fatalf("%s: %v", name, failure)
		}
	}
	mustDeny := func(name, query string, args ...any) {
		t.Helper()
		if failure := attempt(query, args...); failure == nil {
			t.Fatalf("%s crossed persisted participant scope", name)
		}
	}
	conversation := uuid.NewString()
	otherConversation := uuid.NewString()
	mustPass("own conversation", conversationSQL, conversation, tenant, alice, bob, alice, now)
	mustPass("other scoped conversation", conversationSQL,
		otherConversation, otherTenant, carol, dave, carol, now)
	mustDeny("foreign participant", conversationSQL,
		uuid.NewString(), tenant, alice, carol, alice, now)
	mustDeny("duplicate participant", conversationSQL,
		uuid.NewString(), tenant, alice, alice, alice, now)
	mustDeny("foreign requester", conversationSQL,
		uuid.NewString(), tenant, alice, bob, carol, now)
	mustDeny("participant reassignment", `UPDATE social.conversations SET participant_ids=ARRAY[$2::uuid,$3::uuid] WHERE id=$1`,
		conversation, alice, carol)
	mustDeny("requester reassignment", `UPDATE social.conversations SET requested_by_identity_id=$2 WHERE id=$1`,
		conversation, bob)
	mustPass("conversation status", `UPDATE social.conversations SET status='BLOCKED' WHERE id=$1`, conversation)
	messageSQL := `INSERT INTO social.direct_messages
	 (id,tenant_id,country,conversation_id,sender_identity_id,body,status,created_at)
	 VALUES($1,$2,'IN',$3,$4,'Scoped text','DELIVERED',$5)`
	mustPass("own message", messageSQL, uuid.NewString(), tenant, conversation, alice, now)
	mustDeny("foreign message sender", messageSQL, uuid.NewString(), tenant, conversation, carol, now)
	mustDeny("foreign conversation message", messageSQL, uuid.NewString(), tenant, otherConversation, alice, now)
	callSQL := `INSERT INTO social.call_sessions
	 (id,tenant_id,country,conversation_id,initiator_identity_id,kind,status,expires_at,created_at)
	 VALUES($1,$2,'IN',$3,$4,'AUDIO','RINGING',$5,$6)`
	call := uuid.NewString()
	mustPass("own call", callSQL, call, tenant, conversation, alice, now.Add(time.Hour), now)
	mustDeny("foreign call initiator", callSQL, uuid.NewString(), tenant, conversation, carol, now.Add(time.Hour), now)
	mustDeny("foreign conversation call", callSQL, uuid.NewString(), tenant, otherConversation, alice, now.Add(time.Hour), now)
	mustDeny("call reassignment", `UPDATE social.call_sessions SET initiator_identity_id=$2 WHERE id=$1`, call, bob)
	mustPass("call state", `UPDATE social.call_sessions SET status='CONNECTED' WHERE id=$1`, call)
	signalSQL := `INSERT INTO social.call_signals
	 (tenant_id,country,call_id,sender_identity_id,signal_type,payload_digest,created_at)
	 VALUES($1,$2,$3,$4,'OFFER',repeat('a',64),$5)`
	mustPass("own call signal", signalSQL, tenant, "IN", call, bob, now)
	mustDeny("foreign call signal country", signalSQL, tenant, "NG", call, bob, now)

	// The previous composite keys guard tenant/country, but a local profile
	// outside this conversation can still initiate or signal a call.
	invalidCall := uuid.NewString()
	mustPass("historical nonparticipant call", callSQL,
		invalidCall, tenant, conversation, erin, now.Add(time.Hour), now)
	callGuardSQL, err := os.ReadFile("../../migrations/social/000016_call_participant_scope.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	upgrade, err = pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = upgrade.Exec(ctx, string(callGuardSQL)); err == nil {
		t.Fatal("historical nonparticipant call passed upgrade")
	}
	_ = upgrade.Rollback(ctx)
	if _, err = pool.Exec(ctx, `DELETE FROM social.call_sessions WHERE id=$1`, invalidCall); err != nil {
		t.Fatal(err)
	}
	upgrade, err = pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = upgrade.Exec(ctx, string(callGuardSQL)); err != nil {
		_ = upgrade.Rollback(ctx)
		t.Fatalf("install call participant guards: %v", err)
	}
	if err = upgrade.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	mustDeny("nonparticipant call initiator", callSQL,
		uuid.NewString(), tenant, conversation, erin, now.Add(time.Hour), now)
	mustDeny("nonparticipant call signal sender", signalSQL, tenant, "IN", call, erin, now)
	mustDeny("signal sender reassignment", `UPDATE social.call_signals
	 SET sender_identity_id=$2 WHERE call_id=$1`, call, erin)
	mustPass("participant call signal", signalSQL, tenant, "IN", call, alice, now)
}
