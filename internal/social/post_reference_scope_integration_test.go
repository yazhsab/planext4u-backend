//go:build integration

package social

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestPersistedPostReferenceScopesAndConcurrentEngagement(t *testing.T) {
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
	tenant, otherTenant := uuid.NewString(), uuid.NewString()
	alice, bob, carol := uuid.NewString(), uuid.NewString(), uuid.NewString()
	ownPost, otherPost := uuid.NewString(), uuid.NewString()
	ownCollection, otherCollection := uuid.NewString(), uuid.NewString()
	now := time.Now().UTC()
	for _, row := range []struct{ id, tenant, handle string }{
		{alice, tenant, "graph_alice"}, {bob, tenant, "graph_bob"},
		{carol, otherTenant, "graph_carol"},
	} {
		if _, err = pool.Exec(ctx, `INSERT INTO social.profiles
		 (identity_id,tenant_id,country,handle,display_name,created_at,updated_at)
		 VALUES($1,$2,'IN',$3,'Synthetic graph member',$4,$4)`, row.id, row.tenant, row.handle, now); err != nil {
			t.Fatal(err)
		}
	}
	for _, row := range []struct{ id, tenant, author string }{
		{ownPost, tenant, alice}, {otherPost, otherTenant, carol},
	} {
		if _, err = pool.Exec(ctx, `INSERT INTO social.posts
		 (id,tenant_id,country,author_identity_id,revision,body,status,ranking_version,created_at,updated_at)
		 VALUES($1,$2,'IN',$3,1,'Scoped post','PUBLISHED','graph-v1',$4,$4)`,
			row.id, row.tenant, row.author, now); err != nil {
			t.Fatal(err)
		}
	}
	for _, row := range []struct{ id, tenant, owner string }{
		{ownCollection, tenant, alice}, {otherCollection, otherTenant, carol},
	} {
		if _, err = pool.Exec(ctx, `INSERT INTO social.collections
		 (id,tenant_id,country,owner_identity_id,name,created_at,updated_at)
		 VALUES($1,$2,'IN',$3,'Saved posts',$4,$4)`, row.id, row.tenant, row.owner, now); err != nil {
			t.Fatal(err)
		}
	}
	// The prior single-column FK accepts this cross-tenant link. The upgrade
	// must refuse it before installing guards, then succeed after repair.
	if _, err = pool.Exec(ctx, `INSERT INTO social.post_engagement
	 (tenant_id,country,post_id,actor_identity_id,kind,created_at)
	 VALUES($1,'IN',$2,$3,'LIKE',$4)`, tenant, otherPost, alice, now); err != nil {
		t.Fatal(err)
	}
	guardSQL, err := os.ReadFile("../../migrations/social/000013_post_reference_scope_guard.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	upgrade, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err = upgrade.Exec(ctx, string(guardSQL))
	if err == nil || !strings.Contains(err.Error(), "existing social post reference crosses") {
		t.Fatalf("historical cross-tenant link passed upgrade: %v", err)
	}
	_ = upgrade.Rollback(ctx)
	if _, err = pool.Exec(ctx, `DELETE FROM social.post_engagement WHERE tenant_id=$1 AND post_id=$2`, tenant, otherPost); err != nil {
		t.Fatal(err)
	}
	upgrade, err = pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = upgrade.Exec(ctx, string(guardSQL)); err != nil {
		_ = upgrade.Rollback(ctx)
		t.Fatalf("install post scope guard: %v", err)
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
			t.Fatalf("%s crossed persisted scope", name)
		}
	}
	commentSQL := `INSERT INTO social.comments
	 (id,tenant_id,country,post_id,parent_id,author_identity_id,depth,body,status,created_at)
	 VALUES($1,$2,'IN',$3,$4,$5,$6,'Scoped comment','PUBLISHED',$7)`
	commentID, otherComment := uuid.NewString(), uuid.NewString()
	mustPass("own comment", commentSQL, commentID, tenant, ownPost, nil, alice, 0, now)
	mustPass("foreign post own comment", commentSQL, otherComment, otherTenant, otherPost, nil, carol, 0, now)
	mustDeny("cross-tenant comment", commentSQL, uuid.NewString(), tenant, otherPost, nil, alice, 0, now)
	mustDeny("cross-post comment parent", commentSQL, uuid.NewString(), tenant, ownPost, otherComment, alice, 1, now)
	mustPass("own threaded comment", commentSQL, uuid.NewString(), tenant, ownPost, commentID, bob, 1, now)
	mustDeny("comment reassignment", `UPDATE social.comments SET post_id=$2 WHERE id=$1`, commentID, otherPost)
	mustPass("comment removal", `UPDATE social.comments SET status='REMOVED' WHERE id=$1`, commentID)
	engagementSQL := `INSERT INTO social.post_engagement
	 (tenant_id,country,post_id,actor_identity_id,kind,created_at)
	 VALUES($1,'IN',$2,$3,$4,$5)`
	mustPass("own engagement", engagementSQL, tenant, ownPost, alice, "LIKE", now)
	mustDeny("cross-tenant engagement", engagementSQL, tenant, otherPost, alice, "SAVE", now)
	mustDeny("engagement reassignment", `UPDATE social.post_engagement SET post_id=$3
	 WHERE tenant_id=$1 AND post_id=$2 AND actor_identity_id=$4`, tenant, ownPost, otherPost, alice)
	shareSQL := `INSERT INTO social.post_shares
	 (id,tenant_id,country,post_id,actor_identity_id,channel,created_at)
	 VALUES($1,$2,'IN',$3,$4,'LINK',$5)`
	shareID := uuid.NewString()
	mustPass("own share", shareSQL, shareID, tenant, ownPost, alice, now)
	mustDeny("cross-tenant share", shareSQL, uuid.NewString(), tenant, otherPost, alice, now)
	mustDeny("share reassignment", `UPDATE social.post_shares SET actor_identity_id=$2 WHERE id=$1`, shareID, bob)
	reportSQL := `INSERT INTO social.reports
	 (id,tenant_id,country,post_id,reporter_identity_id,reason,details,status,created_at,updated_at)
	 VALUES($1,$2,'IN',$3,$4,'SPAM','Synthetic report','OPEN',$5,$5)`
	reportID := uuid.NewString()
	mustPass("own-scope report", reportSQL, reportID, tenant, ownPost, bob, now)
	mustDeny("cross-tenant report", reportSQL, uuid.NewString(), tenant, otherPost, bob, now)
	mustDeny("report reassignment", `UPDATE social.reports SET reporter_identity_id=$2 WHERE id=$1`, reportID, alice)
	mustPass("report decision", `UPDATE social.reports SET status='DECIDED',decision='DISMISS',updated_at=$2 WHERE id=$1`, reportID, now.Add(time.Minute))
	mustPass("own saved post", `INSERT INTO social.collection_posts(collection_id,post_id,created_at)
	 VALUES($1,$2,$3)`, ownCollection, ownPost, now)
	mustDeny("cross-tenant saved post", `INSERT INTO social.collection_posts(collection_id,post_id,created_at)
	 VALUES($1,$2,$3)`, ownCollection, otherPost, now)
	mustDeny("saved post reassignment", `UPDATE social.collection_posts SET post_id=$2 WHERE collection_id=$1`, ownCollection, otherPost)
	mustDeny("post tenant reassignment", `UPDATE social.posts SET tenant_id=$2 WHERE id=$1`, ownPost, otherTenant)
	mustPass("post content update", `UPDATE social.posts SET body='Edited own post' WHERE id=$1`, ownPost)
	mustDeny("collection owner reassignment", `UPDATE social.collections SET owner_identity_id=$2 WHERE id=$1`, ownCollection, bob)
	mustPass("collection rename", `UPDATE social.collections SET name='Saved again' WHERE id=$1`, ownCollection)

	// Two independent engagement inserts may each update the same post count.
	// The reference guard must not hold a shared lock that needs upgrading.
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
		tx    pgx.Tx
		actor string
		kind  string
	}{{first, alice, "SAVE"}, {second, bob, "LIKE"}} {
		if _, err = item.tx.Exec(ctx, `SET LOCAL ROLE planext4u_social_runtime`); err != nil {
			t.Fatal(err)
		}
		if _, err = item.tx.Exec(ctx, engagementSQL, tenant, ownPost,
			item.actor, item.kind, now); err != nil {
			t.Fatalf("parallel engagement insert: %v", err)
		}
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, tx := range []pgx.Tx{first, second} {
		go func(transaction pgx.Tx) {
			<-start
			_, updateErr := transaction.Exec(ctx,
				`UPDATE social.posts SET like_count=like_count+1 WHERE id=$1`, ownPost)
			if updateErr == nil {
				updateErr = transaction.Commit(ctx)
			}
			results <- updateErr
		}(tx)
	}
	close(start)
	for range 2 {
		if err = <-results; err != nil {
			t.Fatalf("parallel post count update: %v", err)
		}
	}

	// The old single-column profile FKs permit a foreign actor under a local
	// tenant. The next upgrade must reject this existing row, then enforce the
	// same rule for future writes after the row is repaired.
	mustPass("historical foreign actor", engagementSQL, tenant, ownPost, carol, "SAVE", now)
	profileGuardSQL, err := os.ReadFile("../../migrations/social/000014_profile_scope_foreign_keys.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	upgrade, err = pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err = upgrade.Exec(ctx, string(profileGuardSQL))
	if err == nil {
		t.Fatal("historical foreign actor passed profile-scope upgrade")
	}
	_ = upgrade.Rollback(ctx)
	if _, err = pool.Exec(ctx, `DELETE FROM social.post_engagement
	 WHERE tenant_id=$1 AND post_id=$2 AND actor_identity_id=$3`, tenant, ownPost, carol); err != nil {
		t.Fatal(err)
	}
	upgrade, err = pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = upgrade.Exec(ctx, string(profileGuardSQL)); err != nil {
		_ = upgrade.Rollback(ctx)
		t.Fatalf("install profile scope keys: %v", err)
	}
	if err = upgrade.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	mustDeny("foreign engagement actor", engagementSQL, tenant, ownPost, carol, "SAVE", now)
	mustDeny("foreign comment author", commentSQL, uuid.NewString(), tenant, ownPost, nil, carol, 0, now)
	mustDeny("foreign share actor", shareSQL, uuid.NewString(), tenant, ownPost, carol, now)
	mustDeny("foreign report author", reportSQL, uuid.NewString(), tenant, ownPost, carol, now)
	mustDeny("foreign post author", `INSERT INTO social.posts
	 (id,tenant_id,country,author_identity_id,revision,body,status,ranking_version,created_at,updated_at)
	 VALUES($1,$2,'IN',$3,1,'Foreign author','PUBLISHED','graph-v1',$4,$4)`,
		uuid.NewString(), tenant, carol, now)
	mustDeny("foreign collection owner", `INSERT INTO social.collections
	 (id,tenant_id,country,owner_identity_id,name,created_at,updated_at)
	 VALUES($1,$2,'IN',$3,'Foreign saved',$4,$4)`, uuid.NewString(), tenant, carol, now)
	mustDeny("profile country reassignment", `UPDATE social.profiles SET country='NG' WHERE identity_id=$1`, alice)
	mustPass("own profile edit", `UPDATE social.profiles SET display_name='Edited member' WHERE identity_id=$1`, alice)
	mustPass("valid scoped engagement", engagementSQL, tenant, ownPost, bob, "SAVE", now)
}
