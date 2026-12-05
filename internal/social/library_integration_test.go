//go:build integration

package social

import (
	"context"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"os"
	"sync"
	"testing"
	"time"
)

func TestPostgresSocialLibraryPrivacyPaginationAndRequestReplay(t *testing.T) {
	dsn := os.Getenv("SOCIAL_LIBRARY_DATABASE_TEST_URL")
	if dsn == "" {
		t.Skip("SOCIAL_LIBRARY_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	catalogue, err := migrations.Discover("../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	runner, _ := migrations.NewRunner(conn.Conn())
	if err = runner.Up(ctx, catalogue, "all"); err != nil {
		t.Fatal(err)
	}
	conn.Release()
	now := time.Now().UTC().Truncate(time.Microsecond)
	tenant := uuid.NewString()
	viewer := Actor{TenantID: tenant, Country: "IN", Subject: uuid.NewString(), Roles: []string{"CUSTOMER"}}
	owner := viewer
	owner.Subject = uuid.NewString()
	public := viewer
	public.Subject = uuid.NewString()
	for index, actor := range []Actor{viewer, owner, public} {
		if _, err = pool.Exec(ctx, `INSERT INTO social.profiles(identity_id,tenant_id,country,handle,display_name,private,created_at,updated_at) VALUES($1,$2,'IN',$3,$4,$5,$6,$6)`, actor.Subject, tenant, "library_"+actor.Subject[:8], "Library member", index == 1, now); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = pool.Exec(ctx, `INSERT INTO social.policies(tenant_id,country,version,ranking_model,story_ttl_seconds,reel_ttl_seconds,media_retention_seconds,presence_ttl_seconds,call_ttl_seconds,updated_at) VALUES($1,'IN','library-v1','library-v1',86400,2592000,2592000,120,120,$2)`, tenant, now); err != nil {
		t.Fatal(err)
	}
	service, _ := NewPostgresService(pool, func() time.Time { return now }, nil)
	privatePost, _, err := service.CreatePost(owner, "library-private-post-0001", CreatePostRequest{Body: "Private saved content"})
	if err != nil {
		t.Fatal(err)
	}
	publicPost, _, err := service.CreatePost(public, "library-public-post-0001", CreatePostRequest{Body: "Public saved content"})
	if err != nil {
		t.Fatal(err)
	}
	collection, _, err := service.CreateCollection(viewer, "library-pg-collection-001", "Private collection")
	if err != nil {
		t.Fatal(err)
	}
	_, _, _ = service.CreateCollection(viewer, "library-pg-collection-002", "Another collection")
	page, err := service.Collections(viewer, "", 1)
	if err != nil || len(page.Items) != 1 || page.NextCursor == "" {
		t.Fatalf("list %+v %v", page, err)
	}
	next, err := service.Collections(viewer, page.NextCursor, 1)
	if err != nil || len(next.Items) != 1 || next.Items[0].ID == page.Items[0].ID {
		t.Fatalf("next %+v %v", next, err)
	}
	for _, other := range []Actor{owner, {TenantID: uuid.NewString(), Country: "IN", Subject: viewer.Subject, Roles: viewer.Roles}, {TenantID: tenant, Country: "GH", Subject: viewer.Subject, Roles: viewer.Roles}} {
		if _, err = service.CollectionContent(other, collection.ID, "", 20); !errors.Is(err, ErrNotFound) {
			t.Fatalf("collection scope leaked %v", err)
		}
		if _, err = service.Collections(other, page.NextCursor, 1); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("cursor crossed scope %v", err)
		}
	}
	follow, _, err := service.Follow(viewer, "library-pg-request-0001", owner.Subject)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = service.Follow(public, "library-pg-request-0002", owner.Subject); err != nil {
		t.Fatal(err)
	}
	inbox, err := service.FollowRequests(owner, "", 1)
	if err != nil || len(inbox.Items) != 1 || inbox.NextCursor == "" {
		t.Fatalf("inbox %+v %v", inbox, err)
	}
	more, err := service.FollowRequests(owner, inbox.NextCursor, 1)
	if err != nil || len(more.Items) != 1 || more.Items[0].ID == inbox.Items[0].ID {
		t.Fatalf("inbox next %+v %v", more, err)
	}
	if _, err = service.FollowRequests(viewer, inbox.NextCursor, 1); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("inbox cursor crossed owner %v", err)
	}
	if _, _, err = service.AcceptFollowRequest(owner, "library-pg-accept-0001", viewer.Subject, follow.ID); err != nil {
		t.Fatal(err)
	}
	if _, replay, err := service.AcceptFollowRequest(owner, "library-pg-accept-0001", viewer.Subject, follow.ID); err != nil || !replay {
		t.Fatalf("stable replay %v %v", replay, err)
	}
	if profile, err := service.Profile(owner, owner.Subject); err != nil || profile.FollowerCount != 1 {
		t.Fatalf("duplicate accept count %+v %v", profile, err)
	}
	if _, _, err = service.SetCollectionPost(viewer, "library-pg-save-private-01", collection.ID, privatePost.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, _, err = service.SetCollectionPost(viewer, "library-pg-save-public-01", collection.ID, publicPost.ID, true); err != nil {
		t.Fatal(err)
	}
	content, err := service.CollectionContent(viewer, collection.ID, "", 1)
	if err != nil || len(content.Items) != 1 || content.NextCursor == "" {
		t.Fatalf("post pagination %+v %v", content, err)
	}
	rest, err := service.CollectionContent(viewer, collection.ID, content.NextCursor, 1)
	if err != nil || len(rest.Items) != 1 || rest.Items[0].ID == content.Items[0].ID {
		t.Fatalf("post next %+v %v", rest, err)
	}
	_, _, err = service.SetRelationship(owner, "library-pg-block-0001", viewer.Subject, "BLOCK")
	if err != nil {
		t.Fatal(err)
	}
	content, err = service.CollectionContent(viewer, collection.ID, "", 20)
	if err != nil || len(content.Items) != 1 || content.Items[0].ID != publicPost.ID {
		t.Fatalf("revoked content leaked %+v %v", content, err)
	}
	replay, replayed, err := service.SetCollectionPost(viewer, "library-pg-save-private-01", collection.ID, privatePost.ID, true)
	if err != nil || !replayed || len(replay.PostIDs) != 1 || replay.PostIDs[0] != publicPost.ID {
		t.Fatalf("stale command receipt leaked %+v %v", replay, err)
	}
	if _, _, err = service.AcceptFollowRequest(owner, "library-pg-accept-0001", viewer.Subject, follow.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoked accept replay succeeded %v", err)
	}
	if _, _, err = service.SetCollectionPost(viewer, "library-pg-remove-revoked", collection.ID, privatePost.ID, false); err != nil {
		t.Fatal(err)
	}
	if _, _, err = service.SetRelationship(owner, "library-pg-unblock-0001", viewer.Subject, "NONE"); err != nil {
		t.Fatal(err)
	}
	fresh, _, err := service.Follow(viewer, "library-pg-request-cycle2", owner.Subject)
	if err != nil {
		t.Fatal(err)
	}
	if fresh.ID == follow.ID {
		t.Fatal("new request reused revoked identity")
	}
	if _, _, err = service.AcceptFollowRequest(owner, "library-pg-stale-inbox-01", viewer.Subject, follow.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale inbox accepted fresh request %v", err)
	}
	if _, err = pool.Exec(ctx, `UPDATE social.posts SET status='REMOVED' WHERE id=$1`, publicPost.ID); err != nil {
		t.Fatal(err)
	}
	content, err = service.CollectionContent(viewer, collection.ID, "", 20)
	if err != nil || len(content.Items) != 0 {
		t.Fatalf("removed content leaked %+v %v", content, err)
	}
	var group sync.WaitGroup
	failures := make(chan error, 8)
	for range 8 {
		group.Add(1)
		go func() {
			defer group.Done()
			_, _, err := service.AcceptFollowRequest(owner, "library-pg-concurrent-accept", viewer.Subject, fresh.ID)
			if err != nil {
				failures <- err
			}
		}()
	}
	group.Wait()
	close(failures)
	for err := range failures {
		t.Fatal(err)
	}
	if profile, err := service.Profile(owner, owner.Subject); err != nil || profile.FollowerCount != 1 {
		t.Fatalf("concurrent acceptance duplicated count %+v %v", profile, err)
	}
}
