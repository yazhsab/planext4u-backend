//go:build integration

package social

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/media"
)

type ownerVisibilityResolver struct {
	now   time.Time
	after func()
}

func (r ownerVisibilityResolver) ResolvePrivateRead(_ context.Context, c media.PrivateReadClaims) (media.PrivatePresentation, error) {
	if r.after != nil {
		r.after()
	}
	return media.PrivatePresentation{AssetID: c.AssetID, URL: "https://private.invalid/short-lived-test-only", ContentType: "image/png", Width: 2, Height: 2, ExpiresAt: r.now.Add(30 * time.Second)}, nil
}

func TestPostgresSocialOwnerEffectiveDeletionHidesPublishedContentAndPrivateMedia(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "SOCIAL_OWNER_VISIBILITY_DATABASE_TEST_URL")
	now := time.Now().UTC().Truncate(time.Microsecond)
	tenant := uuid.NewString()
	exec := func(q string, args ...any) { socialPrivacyExec(t, ctx, root, q, args...) }
	add := func(country string) Actor {
		t.Helper()
		a := Actor{TenantID: tenant, Country: country, Subject: uuid.NewString(), Roles: []string{"CUSTOMER"}}
		exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at)VALUES($1,$2,'fixture',$1,$3)`, a.Subject, tenant, now)
		exec(`INSERT INTO identity.identity_roles(identity_id,role,granted_at)VALUES($1,'CUSTOMER',$2)`, a.Subject, now)
		exec(`INSERT INTO social.profiles(identity_id,tenant_id,country,handle,display_name,private,created_at,updated_at)VALUES($1,$2,$3,$4,'Owner visibility fixture',false,$5,$5)`, a.Subject, tenant, country, "privacy_"+strings.ReplaceAll(a.Subject, "-", "")[:12], now)
		return a
	}
	viewer, active, due, completed, disabled, future, cancelled := add("IN"), add("IN"), add("IN"), add("IN"), add("IN"), add("IN"), add("IN")
	abroad := add("NG")
	for _, country := range []string{"IN", "NG"} {
		exec(`INSERT INTO social.policies(tenant_id,country,version,ranking_model,story_ttl_seconds,reel_ttl_seconds,media_retention_seconds,presence_ttl_seconds,call_ttl_seconds,updated_at)VALUES($1,$2,'owner-privacy-v1','owner-privacy-v1',86400,2592000,2592000,120,120,$3)`, tenant, country, now)
	}
	pool := socialRestrictedSingleton(t, ctx, root)
	service, _ := NewPostgresService(pool, func() time.Time { return now }, nil)
	service.SetMediaValidator(domainTestMediaAuthority{})
	if err := service.EnableRecipientDiscovery(ctx); err != nil {
		t.Fatal(err)
	}
	if err := service.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	posts := map[string]Post{}
	stories := map[string]EphemeralContent{}
	assets := map[string]string{}
	storyRequests := map[string]CreateEphemeralRequest{}
	for _, a := range []Actor{active, due, completed, disabled, future, cancelled, abroad} {
		asset, job := uuid.NewString(), uuid.NewString()
		assets[a.Subject] = asset
		exec(`UPDATE social.profiles SET avatar_asset_id=$2 WHERE identity_id=$1`, a.Subject, asset)
		p, _, err := service.CreatePost(a, "privacy-post-"+a.Subject, CreatePostRequest{Body: "Published owner content", MediaAssetIDs: []string{asset}})
		if err != nil {
			t.Fatal(err)
		}
		posts[a.Subject] = p
		exec(`INSERT INTO social.media_jobs(id,tenant_id,country,owner_identity_id,media_asset_id,kind,state,scan_status,blur_status,transcode_status,retention_until,created_at)VALUES($1,$2,$3,$4,$5,'IMAGE','READY','CLEAN','NOT_REQUIRED','NOT_REQUIRED',$6,$7)`, job, tenant, a.Country, a.Subject, asset, now.Add(time.Hour), now)
		req := CreateEphemeralRequest{Kind: "STORY", MediaJobID: job, Caption: "Published story"}
		storyRequests[a.Subject] = req
		story, _, err := service.CreateEphemeral(a, "privacy-story-"+a.Subject, req)
		if err != nil {
			t.Fatal(err)
		}
		stories[a.Subject] = story
		exec(`INSERT INTO social.comments(id,tenant_id,country,post_id,author_identity_id,depth,body,status,created_at)VALUES($1,$2,'IN',$3,$4,0,'Published comment','PUBLISHED',$5)`, uuid.NewString(), tenant, posts[active.Subject].ID, a.Subject, now)
	}
	collection, _, err := service.CreateCollection(viewer, "privacy-collection-original", "Saved privacy cases")
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range []Actor{active, due, completed, disabled, future, cancelled} {
		if _, _, err = service.SetCollectionPost(viewer, "privacy-save-"+a.Subject, collection.ID, posts[a.Subject].ID, true); err != nil {
			t.Fatal(err)
		}
	}
	// A real committed receipt is intentionally retained; it must not disclose an
	// old author snapshot or old collection membership after current source denial.
	commentRequest := CreateCommentRequest{Body: "Original replayed comment"}
	comment, _, err := service.CreateComment(due, "privacy-comment-original", posts[active.Subject].ID, commentRequest)
	if err != nil {
		t.Fatal(err)
	}
	_ = comment
	for _, a := range []Actor{due, completed, future, cancelled} {
		status := "SCHEDULED"
		effective := now.Add(-time.Minute)
		if a.Subject == completed.Subject {
			status = "COMPLETED"
			effective = now.Add(time.Hour)
		}
		if a.Subject == future.Subject {
			effective = now.Add(time.Hour)
		}
		if a.Subject == cancelled.Subject {
			status = "CANCELLED"
		}
		exec(`INSERT INTO identity.account_deletion_requests(id,identity_id,status,requested_at,effective_at)VALUES($1,$2,$3,$4,$5)`, uuid.NewString(), a.Subject, status, now.Add(-time.Hour), effective)
	}
	exec(`UPDATE identity.identities SET disabled_at=$2 WHERE id=$1`, disabled.Subject, now)
	hidden := []Actor{due, completed, disabled}
	t.Run("all-public-read-surfaces-deny-current-owner", func(t *testing.T) {
		for _, a := range hidden {
			if _, e := service.Post(viewer, posts[a.Subject].ID); !errors.Is(e, ErrNotFound) {
				t.Fatal("post", e)
			}
			if _, e := service.Profile(viewer, a.Subject); !errors.Is(e, ErrNotFound) {
				t.Fatal("profile", e)
			}
			if _, e := service.ProfileByHandle(viewer, "privacy_"+strings.ReplaceAll(a.Subject, "-", "")[:12]); !errors.Is(e, ErrNotFound) {
				t.Fatal("handle", e)
			}
			if _, e := service.ProfileContent(viewer, a.Subject, "POSTS"); !errors.Is(e, ErrNotFound) {
				t.Fatal("profile posts", e)
			}
			if _, e := service.Comments(viewer, posts[a.Subject].ID); !errors.Is(e, ErrNotFound) {
				t.Fatal("post comments", e)
			}
			if _, e := service.postVisualBinding(ctx, viewer, posts[a.Subject].ID, assets[a.Subject]); !errors.Is(e, ErrNotFound) {
				t.Fatal("post media", e)
			}
			if _, e := service.ephemeralVisualBinding(ctx, viewer, stories[a.Subject].ID); !errors.Is(e, ErrNotFound) {
				t.Fatal("story media", e)
			}
			if e := service.authorizeAvatar(ctx, viewer, a.Subject, assets[a.Subject]); !errors.Is(e, ErrNotFound) {
				t.Fatal("avatar", e)
			}
		}
		feed, e := service.Feed(viewer, "", 1)
		if e != nil || len(feed.Items) != 1 {
			t.Fatal("hidden owners starved SQL page", feed, e)
		}
		for _, p := range feed.Items {
			for _, a := range hidden {
				if p.Author.ID == a.Subject {
					t.Fatal("feed owner leaked")
				}
			}
		}
		comments, e := service.Comments(viewer, posts[active.Subject].ID)
		if e != nil {
			t.Fatal(e)
		}
		for _, c := range comments {
			for _, a := range hidden {
				if c.Author.ID == a.Subject {
					t.Fatal("comment author leaked")
				}
			}
		}
		ephemeral, e := service.Ephemeral(viewer)
		if e != nil || len(ephemeral) != 3 {
			t.Fatal("stories/future/cancelled scope", len(ephemeral), e)
		}
		for _, item := range ephemeral {
			for _, a := range hidden {
				if item.Author.ID == a.Subject {
					t.Fatal("story author leaked")
				}
			}
		}
		contents, e := service.CollectionContent(viewer, collection.ID, "", 20)
		if e != nil || len(contents.Items) != 3 {
			t.Fatal("saved content", len(contents.Items), e)
		}
		for _, a := range []Actor{active, future, cancelled} {
			if _, e := service.Post(viewer, posts[a.Subject].ID); e != nil {
				t.Fatal("active/future/cancelled hidden", e)
			}
		}
		if _, e := service.Post(viewer, posts[abroad.Subject].ID); !errors.Is(e, ErrNotFound) {
			t.Fatal("country leaked", e)
		}
	})
	t.Run("database-deadline-with-stale-app-clock-and-follow-requests", func(t *testing.T) {
		next := add("IN")
		p, _, e := service.CreatePost(next, "privacy-future-deadline", CreatePostRequest{Body: "Visible until scheduled deadline"})
		if e != nil {
			t.Fatal(e)
		}
		var deadline time.Time
		if e = root.QueryRow(ctx, `SELECT clock_timestamp()+interval '200 milliseconds'`).Scan(&deadline); e != nil {
			t.Fatal(e)
		}
		exec(`INSERT INTO identity.account_deletion_requests(id,identity_id,status,requested_at,effective_at)VALUES($1,$2,'SCHEDULED',$3,$4)`, uuid.NewString(), next.Subject, now.Add(-time.Hour), deadline)
		if _, e = service.Post(viewer, p.ID); e != nil {
			t.Fatal("premature deadline denial", e)
		}
		for _, a := range []Actor{due, active} {
			exec(`INSERT INTO social.follows(id,tenant_id,country,follower_identity_id,following_identity_id,status,created_at,updated_at)VALUES($1,$2,'IN',$3,$4,'PENDING',$5,$5)`, uuid.NewString(), tenant, a.Subject, viewer.Subject, now)
		}
		requests, e := service.FollowRequests(viewer, "", 1)
		if e != nil || len(requests.Items) != 1 || requests.Items[0].FollowerID != active.Subject {
			t.Fatal("inactive follower starved live page", requests, e)
		}
		// No source mutation or caller-clock advance causes this denial.
		for {
			var past bool
			if e = root.QueryRow(ctx, `SELECT clock_timestamp()>=$1`, deadline).Scan(&past); e != nil {
				t.Fatal(e)
			}
			if past {
				break
			}
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(5 * time.Millisecond):
			}
		}
		if _, e = service.Post(viewer, p.ID); !errors.Is(e, ErrNotFound) {
			t.Fatal("stale service clock extended deadline", e)
		}
	})
	t.Run("current-source-wins-over-receipt-after-restart", func(t *testing.T) {
		restarted, _ := NewPostgresService(pool, func() time.Time { return now }, nil)
		restarted.SetMediaValidator(domainTestMediaAuthority{})
		if e := restarted.EnableRecipientDiscovery(ctx); e != nil {
			t.Fatal(e)
		}
		if _, _, e := restarted.CreatePost(due, "privacy-post-"+due.Subject, CreatePostRequest{Body: "Published owner content", MediaAssetIDs: []string{assets[due.Subject]}}); !errors.Is(e, ErrNotFound) {
			t.Fatal("post receipt bypass", e)
		}
		if _, _, e := restarted.CreateComment(due, "privacy-comment-original", posts[active.Subject].ID, commentRequest); !errors.Is(e, ErrNotFound) {
			t.Fatal("comment receipt bypass", e)
		}
		if _, _, e := restarted.CreateEphemeral(due, "privacy-story-"+due.Subject, storyRequests[due.Subject]); !errors.Is(e, ErrNotFound) {
			t.Fatal("story receipt bypass", e)
		}
		current, replay, e := restarted.SetCollectionPost(viewer, "privacy-save-"+due.Subject, collection.ID, posts[due.Subject].ID, true)
		if e != nil || !replay || len(current.PostIDs) != 3 {
			t.Fatal("collection receipt preserved stale source IDs", len(current.PostIDs), replay, e)
		}
	})
	t.Run("signer-callback-cannot-restore-disabled-owner", func(t *testing.T) {
		for _, kind := range []string{"post", "story", "avatar"} {
			service.SetPrivateReadResolver(ownerVisibilityResolver{now: now, after: func() { exec(`UPDATE identity.identities SET disabled_at=$2 WHERE id=$1`, active.Subject, now) }})
			var e error
			switch kind {
			case "post":
				_, e = service.ResolvePostMedia(viewer, posts[active.Subject].ID, assets[active.Subject])
			case "story":
				_, e = service.ResolveEphemeralMedia(viewer, stories[active.Subject].ID)
			case "avatar":
				_, e = service.ResolveAvatar(ctx, viewer, active.Subject, assets[active.Subject])
			}
			exec(`UPDATE identity.identities SET disabled_at=NULL WHERE id=$1`, active.Subject)
			if !errors.Is(e, ErrNotFound) {
				t.Fatal("late media URL escaped current owner denial", kind, e)
			}
		}
	})
	t.Run("http-hidden-matches-unknown-and-authority-outage-is-an-error", func(t *testing.T) {
		handler, e := NewHandler(service)
		if e != nil {
			t.Fatal(e)
		}
		request := func(path string) *httptest.ResponseRecorder {
			r := httptest.NewRequest(http.MethodGet, path, nil)
			r.Header.Set("X-Planext4u-Tenant", tenant)
			r.Header.Set("X-Planext4u-Country", "IN")
			r.Header.Set("X-Planext4u-Subject", viewer.Subject)
			r.Header.Set("X-Planext4u-Roles", "CUSTOMER")
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			return w
		}
		for _, base := range []string{"/v1/social/posts/", "/v1/social/profiles/"} {
			id := due.Subject
			if strings.Contains(base, "posts") {
				id = posts[due.Subject].ID
			}
			hidden, unknown := request(base+id), request(base+uuid.NewString())
			if hidden.Code != 404 || unknown.Code != 404 || hidden.Body.String() != unknown.Body.String() {
				t.Fatal("HTTP disclosed deleted vs unknown source", hidden.Code, unknown.Code, hidden.Body.String(), unknown.Body.String())
			}
		}
		exec(`REVOKE EXECUTE ON FUNCTION identity.social_messaging_allowed(text,text,text) FROM planext4u_social_runtime`)
		defer exec(`GRANT EXECUTE ON FUNCTION identity.social_messaging_allowed(text,text,text) TO planext4u_social_runtime`)
		if e = service.Ready(ctx); e == nil {
			t.Fatal("missing identity authority passed readiness")
		}
		if _, e = service.Feed(viewer, "", 20); e == nil {
			t.Fatal("authority outage returned empty or unguarded feed")
		}
		if _, e = service.Profile(viewer, active.Subject); e == nil {
			t.Fatal("authority outage exposed profile")
		}
	})
}
