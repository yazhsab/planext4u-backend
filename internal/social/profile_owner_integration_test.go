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

func ownerPrivate(value bool) *bool { return &value }
func TestPostgresOwnerProfilePrivacyRevisionReplayAndVisibility(t *testing.T) {
	dsn := os.Getenv("SOCIAL_OWNER_PROFILE_DATABASE_TEST_URL")
	if dsn == "" {
		t.Skip("SOCIAL_OWNER_PROFILE_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	connection, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Release()
	catalogue, err := migrations.Discover("../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	runner, _ := migrations.NewRunner(connection.Conn())
	if err = runner.Up(ctx, catalogue, "all"); err != nil {
		t.Fatal(err)
	}
	connection.Release()
	now := time.Now().UTC()
	tenant := uuid.NewString()
	owner := Actor{TenantID: tenant, Country: "IN", Subject: uuid.NewString(), Roles: []string{"CUSTOMER"}}
	viewer := owner
	viewer.Subject = uuid.NewString()
	for _, actor := range []Actor{owner, viewer} {
		if _, err = pool.Exec(ctx, `INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at)VALUES($1,$2,'synthetic',$1,$3)`, actor.Subject, tenant, now); err != nil {
			t.Fatal(err)
		}
		if _, err = pool.Exec(ctx, `INSERT INTO identity.profiles(identity_id,display_name,updated_at)VALUES($1,'Synthetic social owner',$2)`, actor.Subject, now); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = pool.Exec(ctx, `INSERT INTO social.policies(tenant_id,country,version,ranking_model,story_ttl_seconds,reel_ttl_seconds,media_retention_seconds,presence_ttl_seconds,call_ttl_seconds,updated_at)VALUES($1,'IN','owner-v1','owner-v1',86400,2592000,2592000,120,120,$2)`, tenant, now); err != nil {
		t.Fatal(err)
	}
	service, _ := NewPostgresService(pool, func() time.Time { return now }, nil)
	profile, err := service.OwnProfile(owner)
	if err != nil || !profile.Private || profile.Revision != 1 {
		t.Fatalf("new profile auto-public: %+v %v", profile, err)
	}
	if _, err = service.OwnProfile(viewer); err != nil {
		t.Fatal(err)
	}
	input := OwnerProfileRequest{DisplayName: "Edited display name", Bio: "My private bio", Private: ownerPrivate(false)}
	published, replay, err := service.UpdateOwnProfile(owner, "owner-profile-public-001", profile.Revision, input)
	if err != nil || replay || published.Private || published.Revision != 2 || published.Verified {
		t.Fatalf("public edit: %+v %v %v", published, replay, err)
	}
	post, _, err := service.CreatePost(owner, "owner-profile-post-001", CreatePostRequest{Body: "Public then private content"})
	if err != nil {
		t.Fatal(err)
	}
	collection, _, err := service.CreateCollection(viewer, "owner-profile-collection1", "Saved content")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = service.SetCollectionPost(viewer, "owner-profile-collect-post", collection.ID, post.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, err = service.Post(viewer, post.ID); err != nil {
		t.Fatal(err)
	}
	liked, _, err := service.SetLike(viewer, "owner-privacy-like-replay", post.ID, post.Revision, true)
	if err != nil {
		t.Fatal(err)
	}
	comment, _, err := service.CreateComment(viewer, "owner-privacy-comment-replay", post.ID, CreateCommentRequest{Body: "A formerly public reply"})
	if err != nil {
		t.Fatal(err)
	}
	_ = liked
	_ = comment
	input.Private = ownerPrivate(true)
	hidden, _, err := service.UpdateOwnProfile(owner, "owner-profile-private-001", published.Revision, input)
	if err != nil || !hidden.Private || hidden.Revision != 3 {
		t.Fatalf("private edit: %+v %v", hidden, err)
	}
	if _, err = service.Post(viewer, post.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("post ignored fresh privacy: %v", err)
	}
	if _, _, err := service.SetLike(viewer, "owner-privacy-like-replay", post.ID, post.Revision, true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cached post replay leaked after privacy switch: %v", err)
	}
	if _, _, err := service.CreateComment(viewer, "owner-privacy-comment-replay", post.ID, CreateCommentRequest{Body: "A formerly public reply"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cached comment replay leaked after privacy switch: %v", err)
	}
	feed, err := service.Feed(viewer, "", 20)
	if err != nil || len(feed.Items) != 0 {
		t.Fatalf("feed ignored fresh privacy: %+v %v", feed, err)
	}
	content, err := service.CollectionContent(viewer, collection.ID, "", 20)
	if err != nil || len(content.Items) != 0 {
		t.Fatalf("collection ignored fresh privacy: %+v %v", content, err)
	}
	earlier := OwnerProfileRequest{DisplayName: "Edited display name", Bio: "My private bio", Private: ownerPrivate(false)}
	latest, replay, err := service.UpdateOwnProfile(owner, "owner-profile-public-001", 1, earlier)
	if err != nil || !replay || !latest.Private || latest.Revision != 3 {
		t.Fatalf("replay reverted privacy: %+v %v %v", latest, replay, err)
	}
	if _, _, err = service.UpdateOwnProfile(owner, "owner-profile-public-001", 2, earlier); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("changed replay revision accepted: %v", err)
	}
	cross := owner
	cross.Country = "NG"
	if _, _, err = service.UpdateOwnProfile(cross, "owner-profile-cross-001", 3, input); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-country edited owner: %v", err)
	}
	follow, _, err := service.Follow(viewer, "owner-profile-follow-001", owner.Subject)
	if err != nil || follow.Status != "PENDING" {
		t.Fatalf("private follow autoaccepted: %+v %v", follow, err)
	}
	// Both authors race the same immutable owner revision; only one may publish a change.
	var group sync.WaitGroup
	results := make(chan error, 2)
	for index := 0; index < 2; index++ {
		group.Add(1)
		go func(index int) {
			defer group.Done()
			_, _, err := service.UpdateOwnProfile(owner, "owner-concurrent-"+string(rune('a'+index))+"-001", hidden.Revision, input)
			results <- err
		}(index)
	}
	group.Wait()
	close(results)
	success, conflict := 0, 0
	for err := range results {
		if err == nil {
			success++
		} else if errors.Is(err, ErrConflict) {
			conflict++
		} else {
			t.Fatal(err)
		}
	}
	if success != 1 || conflict != 1 {
		t.Fatalf("concurrent revisions: success=%d conflict=%d", success, conflict)
	}
	actual, err := service.OwnProfile(owner)
	if err != nil || actual.Revision != 4 || !actual.Private || actual.FollowerCount != 0 {
		t.Fatalf("owner facts/counters changed: %+v %v", actual, err)
	}
}
