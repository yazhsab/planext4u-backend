//go:build integration

package social

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestPersistedMessageAndEphemeralScopes(t *testing.T) {
	databaseURL := os.Getenv("SOCIAL_DATABASE_TEST_URL")
	if databaseURL == "" {
		t.Skip("SOCIAL_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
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
		"../../migrations/social/000011_message_ephemeral_scope_guard.up.sql",
		"../../migrations/social/000012_message_scope_lock_order.up.sql",
	} {
		migration, readErr := os.ReadFile(path)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if _, applyErr := pool.Exec(ctx, string(migration)); applyErr != nil {
			t.Fatalf("apply %s: %v", path, applyErr)
		}
	}
	tenant, foreignTenant := uuid.NewString(), uuid.NewString()
	alice, bob, carol := uuid.NewString(), uuid.NewString(), uuid.NewString()
	conversation, foreignConversation := uuid.NewString(), uuid.NewString()
	voice, bobVoice, foreignVoice, image := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	now := time.Now().UTC()
	for _, row := range []struct{ id, tenant, handle string }{
		{alice, tenant, "scope_alice"}, {bob, tenant, "scope_bob"},
		{carol, foreignTenant, "scope_carol"},
	} {
		if _, err = pool.Exec(ctx, `INSERT INTO social.profiles
		 (identity_id,tenant_id,country,handle,display_name,created_at,updated_at)
		 VALUES($1,$2,'IN',$3,'Synthetic scope member',$4,$4)`, row.id, row.tenant, row.handle, now); err != nil {
			t.Fatal(err)
		}
	}
	for _, row := range []struct{ id, tenant, owner, kind string }{
		{voice, tenant, alice, "VOICE"}, {bobVoice, tenant, bob, "VOICE"},
		{foreignVoice, foreignTenant, carol, "VOICE"}, {image, tenant, alice, "IMAGE"},
	} {
		if _, err = pool.Exec(ctx, `INSERT INTO social.media_jobs
		 (id,tenant_id,country,owner_identity_id,media_asset_id,kind,state,
		 scan_status,blur_status,transcode_status,retention_until,created_at)
		 VALUES($1,$2,'IN',$3,$4,$5,'READY','CLEAN','READY','READY',$6,$7)`,
			row.id, row.tenant, row.owner, uuid.NewString(), row.kind, now.Add(time.Hour), now); err != nil {
			t.Fatal(err)
		}
	}
	for _, row := range []struct{ id, tenant, one, two string }{
		{conversation, tenant, alice, bob}, {foreignConversation, foreignTenant, carol, bob},
	} {
		if _, err = pool.Exec(ctx, `INSERT INTO social.conversations
		 (id,tenant_id,country,participant_ids,requested_by_identity_id,status,created_at,updated_at)
		 VALUES($1,$2,'IN',ARRAY[$3::uuid,$4::uuid],$3,'ACCEPTED',$5,$5)`,
			row.id, row.tenant, row.one, row.two, now); err != nil {
			t.Fatal(err)
		}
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
			t.Fatalf("%s crossed persisted scope", name)
		}
	}
	insertMessage := `INSERT INTO social.direct_messages
	 (id,tenant_id,country,conversation_id,sender_identity_id,body,voice_media_job_id,status,created_at)
	 VALUES($1,$2,$3,$4,$5,'Owned text',$6,'DELIVERED',$7)`
	messageID := uuid.NewString()
	mustPass("own sent message", insertMessage, messageID, tenant, "IN", conversation, alice, voice, now)
	mustDeny("nonparticipant sender", insertMessage, uuid.NewString(), tenant, "IN", conversation, carol, nil, now)
	mustDeny("foreign conversation", insertMessage, uuid.NewString(), tenant, "IN", foreignConversation, alice, nil, now)
	mustDeny("wrong conversation country", insertMessage, uuid.NewString(), tenant, "NG", conversation, alice, nil, now)
	mustDeny("other participant voice", insertMessage, uuid.NewString(), tenant, "IN", conversation, alice, bobVoice, now)
	mustDeny("foreign voice", insertMessage, uuid.NewString(), tenant, "IN", conversation, alice, foreignVoice, now)
	mustDeny("image as voice", insertMessage, uuid.NewString(), tenant, "IN", conversation, alice, image, now)
	mustDeny("reassign sender", `UPDATE social.direct_messages SET sender_identity_id=$2 WHERE id=$1`, messageID, bob)
	mustDeny("reassign conversation", `UPDATE social.direct_messages SET conversation_id=$2 WHERE id=$1`, messageID, foreignConversation)
	mustPass("message delivery status", `UPDATE social.direct_messages SET status='READ' WHERE id=$1`, messageID)
	mustDeny("reassign media owner", `UPDATE social.media_jobs SET owner_identity_id=$2 WHERE id=$1`, voice, bob)
	mustPass("media processing state", `UPDATE social.media_jobs SET state='TOMBSTONED' WHERE id=$1`, voice)
	insertCaption := `INSERT INTO social.ephemeral_content
	 (id,tenant_id,country,author_identity_id,media_job_id,kind,caption,status,expires_at,created_at)
	 VALUES($1,$2,$3,$4,$5,'STORY','Owned caption','PUBLISHED',$6,$7)`
	storyID := uuid.NewString()
	mustPass("own story caption", insertCaption, storyID, tenant, "IN", alice, image, now.Add(time.Hour), now)
	mustDeny("foreign story media", insertCaption, uuid.NewString(), tenant, "IN", alice, foreignVoice, now.Add(time.Hour), now)
	mustDeny("other participant story media", insertCaption, uuid.NewString(), tenant, "IN", bob, image, now.Add(time.Hour), now)
	mustDeny("wrong story country", insertCaption, uuid.NewString(), tenant, "NG", alice, image, now.Add(time.Hour), now)
	mustDeny("reassign story author", `UPDATE social.ephemeral_content SET author_identity_id=$2 WHERE id=$1`, storyID, bob)
	mustDeny("reassign story media", `UPDATE social.ephemeral_content SET media_job_id=$2 WHERE id=$1`, storyID, voice)
	mustPass("story expiration", `UPDATE social.ephemeral_content SET status='EXPIRED' WHERE id=$1`, storyID)

	// Two participants can send into one accepted conversation at the same
	// time. Their inserts must not retain shared row locks that deadlock when
	// each sender advances the conversation timestamp before committing.
	first, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = first.Rollback(ctx) }()
	second, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = second.Rollback(ctx) }()
	for _, item := range []struct {
		tx     pgx.Tx
		sender string
	}{{first, alice}, {second, bob}} {
		if _, err = item.tx.Exec(ctx, `SET LOCAL ROLE planext4u_social_runtime`); err != nil {
			t.Fatal(err)
		}
		if _, err = item.tx.Exec(ctx, insertMessage, uuid.NewString(), tenant,
			"IN", conversation, item.sender, nil, now); err != nil {
			t.Fatalf("parallel participant insert: %v", err)
		}
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, tx := range []pgx.Tx{first, second} {
		go func(transaction pgx.Tx) {
			<-start
			_, updateErr := transaction.Exec(ctx,
				`UPDATE social.conversations SET updated_at=clock_timestamp() WHERE id=$1`, conversation)
			if updateErr == nil {
				updateErr = transaction.Commit(ctx)
			}
			results <- updateErr
		}(tx)
	}
	close(start)
	for range 2 {
		if err = <-results; err != nil {
			t.Fatalf("parallel conversation timestamp update: %v", err)
		}
	}
}
