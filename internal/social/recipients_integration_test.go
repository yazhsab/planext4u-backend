//go:build integration

package social

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
)

// The identity source and directory are tested as separate restricted owners.
// No contact/session grants, reward configuration, or message transport is used.
func TestPostgresSocialRecipientSearchPrivacyConsentCursorScopeAndRevocation(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "SOCIAL_RECIPIENTS_DATABASE_TEST_URL")
	now := time.Now().UTC().Truncate(time.Microsecond)
	tenant, otherTenant := uuid.NewString(), uuid.NewString()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := root.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	add := func(scopeTenant, country, handle, name string, private bool) Actor {
		t.Helper()
		id := uuid.NewString()
		exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'fixture',$1,$3)`, id, scopeTenant, now)
		exec(`INSERT INTO identity.identity_roles(identity_id,role,granted_at) VALUES($1,'CUSTOMER',$2)`, id, now)
		exec(`INSERT INTO social.profiles(identity_id,tenant_id,country,handle,display_name,bio,private,created_at,updated_at) VALUES($1,$2,$3,$4,$5,'private-contact@example.test +919999999999', $6,$7,$7)`, id, scopeTenant, country, handle, name, private, now)
		return Actor{TenantID: scopeTenant, Country: country, Subject: id, Roles: []string{"CUSTOMER"}}
	}
	viewer := add(tenant, "IN", "viewer_user", "Viewer Person", true)
	public := add(tenant, "IN", "neighbor_public", "Neighbour Public", false)
	private := add(tenant, "IN", "neighbor_private", "Neighbour Private", true)
	inactive := add(tenant, "IN", "neighbor_aaa_disabled", "Neighbour Disabled", false)
	deleted := add(tenant, "IN", "neighbor_aab_deleted", "Neighbour Deleted", false)
	pending := add(tenant, "IN", "neighbor_aac_future", "Neighbour Future", false)
	foreign := add(otherTenant, "IN", "neighbor_foreign", "Neighbour Foreign", false)
	abroad := add(tenant, "NG", "neighbor_abroad", "Neighbour Abroad", false)
	literal := add(tenant, "IN", "literal_user", "Neighbour_% literal", false)
	slash := add(tenant, "IN", "slash_user", `Neighbour\literal`, false)
	exec(`UPDATE identity.identities SET disabled_at=$2 WHERE id=$1`, inactive.Subject, now)
	for _, v := range []struct {
		actor Actor
		when  time.Time
	}{{deleted, now.Add(-time.Minute)}, {pending, now.Add(time.Hour)}} {
		exec(`INSERT INTO identity.account_deletion_requests(id,identity_id,status,requested_at,effective_at) VALUES($1,$2,'SCHEDULED',$3,$4)`, uuid.NewString(), v.actor.Subject, now.Add(-time.Hour), v.when)
	}
	exec(`INSERT INTO social.policies(tenant_id,country,version,ranking_model,review_terms,story_ttl_seconds,reel_ttl_seconds,media_retention_seconds,presence_ttl_seconds,call_ttl_seconds,like_reward_points,follow_reward_points,share_reward_points,reward_expiry_seconds,updated_at) VALUES($1,'IN','recipient-v1','socio-feed-v1',ARRAY['manual-review'],86400,2592000,2592000,120,120,0,0,0,31536000,$2)`, tenant, now)
	runtime := integrationfixture.RuntimePool(t, ctx, root, "planext4u_social_runtime")
	service, err := NewPostgresService(runtime, func() time.Time { return now }, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = service.SearchRecipients(viewer, RecipientSearchRequest{Query: "neigh"}); !errors.Is(err, ErrRecipientDiscoveryUnavailable) {
		t.Fatal("directory enabled without startup pairing", err)
	}
	if err = service.EnableRecipientDiscovery(ctx); err != nil {
		t.Fatal(err)
	}
	if err = service.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`SELECT * FROM identity.identities LIMIT 1`, `SELECT * FROM identity.profiles LIMIT 1`, `SELECT * FROM identity.sessions LIMIT 1`} {
		_, denied := runtime.Exec(ctx, q)
		var pg *pgconn.PgError
		if !errors.As(denied, &pg) || pg.Code != "42501" {
			t.Fatal("social received broad identity/contact/session read authority", q, denied)
		}
	}
	t.Run("current-identity-and-private-filtering-before-limit", func(t *testing.T) {
		page, e := service.SearchRecipients(viewer, RecipientSearchRequest{Query: "@neighbor", Limit: 1})
		if e != nil || len(page.Items) != 1 || page.Items[0].ProfileID != pending.Subject || page.NextCursor == "" {
			t.Fatal("hidden rows starved first page or future deletion was premature", page, e)
		}
		for _, actor := range []Actor{private, inactive, deleted, foreign, abroad, viewer} {
			if _, e = service.MessagingEntry(viewer, actor.Subject); !errors.Is(e, ErrNotFound) {
				t.Fatal("hidden/self/cross-scope entry disclosed", actor.Subject, e)
			}
		}
		for _, v := range []struct{ q, id string }{{"  Neighbour   Public ", public.Subject}, {"@neighbor_public", public.Subject}, {"neighbour_%", literal.Subject}, {`neighbour\`, slash.Subject}} {
			p, e := service.SearchRecipients(viewer, RecipientSearchRequest{Query: v.q})
			if e != nil || len(p.Items) != 1 || p.Items[0].ProfileID != v.id {
				t.Fatal("literal normalized prefix", v, p, e)
			}
		}
		raw, _ := json.Marshal(page)
		for _, secret := range []string{"private-contact", "9999999999", "bio", "phone", "email", "device", "avatar", "session"} {
			if strings.Contains(string(raw), secret) {
				t.Fatal("private data escaped minimal projection", secret)
			}
		}
		for _, a := range []Actor{{TenantID: otherTenant, Country: "IN", Subject: viewer.Subject, Roles: viewer.Roles}, {TenantID: tenant, Country: "NG", Subject: viewer.Subject, Roles: viewer.Roles}, inactive} {
			if _, e = service.SearchRecipients(a, RecipientSearchRequest{Query: "neigh"}); !errors.Is(e, ErrForbidden) {
				t.Fatal("invalid current actor scope accepted", e)
			}
		}
	})
	t.Run("private-follow-consent-and-current-profile-entry", func(t *testing.T) {
		if _, _, e := service.OpenConversation(viewer, "recipient-raw-private-001", private.Subject); !errors.Is(e, ErrNotFound) {
			t.Fatal("raw ID bypassed private audience", e)
		}
		f, _, e := service.Follow(viewer, "recipient-private-follow-001", private.Subject)
		if e != nil || f.Status != "PENDING" {
			t.Fatal(f, e)
		}
		if _, e = service.MessagingEntry(viewer, private.Subject); !errors.Is(e, ErrNotFound) {
			t.Fatal("pending follow exposed private profile", e)
		}
		if _, _, e = service.AcceptFollow(private, "recipient-private-follow-accept", viewer.Subject); e != nil {
			t.Fatal(e)
		}
		entry, e := service.MessagingEntry(viewer, private.Subject)
		if e != nil || entry.MessagingAction != RecipientRequestMessage {
			t.Fatal(entry, e)
		}
		c, _, e := service.OpenConversation(viewer, "recipient-private-open-001", private.Subject)
		if e != nil || c.Status != "REQUESTED" {
			t.Fatal(c, e)
		}
		if _, _, e = service.SendMessage(viewer, "recipient-before-consent-001", c.ID, SendMessageRequest{Body: "Never sent before consent"}); !errors.Is(e, ErrForbidden) {
			t.Fatal("unaccepted conversation sent message", e)
		}
		entry, e = service.MessagingEntry(private, viewer.Subject)
		if e != nil || entry.MessagingAction != RecipientAcceptRequest || entry.ConversationID != c.ID {
			t.Fatal("explicit incoming invitation invisible to default-private recipient", entry, e)
		}
		accepted, _, e := service.AcceptConversation(private, "recipient-consent-accept-001", c.ID)
		if e != nil || accepted.Status != "ACCEPTED" {
			t.Fatal(accepted, e)
		}
		_, replay, e := service.AcceptConversation(private, "recipient-consent-accept-001", c.ID)
		if e != nil || !replay {
			t.Fatal("accept replay lost", replay, e)
		}
		exec(`DELETE FROM social.follows WHERE tenant_id=$1 AND follower_identity_id=$2 AND following_identity_id=$3`, tenant, viewer.Subject, private.Subject)
		entry, e = service.MessagingEntry(viewer, private.Subject)
		if e != nil || entry.MessagingAction != RecipientMessage {
			t.Fatal("accepted conversation lost original consent", entry, e)
		}
		restarted, _ := NewPostgresService(runtime, func() time.Time { return now }, nil)
		if e = restarted.EnableRecipientDiscovery(ctx); e != nil {
			t.Fatal(e)
		}
		c2, replay, e := restarted.OpenConversation(viewer, "recipient-private-open-001", private.Subject)
		if e != nil || !replay || c2.ID != c.ID || c2.Status != "ACCEPTED" || !member("MESSAGE", c2.AllowedActions) {
			t.Fatal("restart changed conversation identity", c2, replay, e)
		}
		for _, a := range []Actor{viewer, private} {
			target := private.Subject
			if a.Subject == private.Subject {
				target = viewer.Subject
			}
			if _, _, e = restarted.SetRelationship(a, "recipient-feed-mute-"+a.Subject, target, "MUTE"); e != nil {
				t.Fatal(e)
			}
		}
		entry, e = restarted.MessagingEntry(viewer, private.Subject)
		if e != nil || entry.Relationship != "MUTED" || entry.MessagingAction != RecipientMessage {
			t.Fatal("feed mute became messaging denial", entry, e)
		}
		if _, _, e = restarted.SetRelationship(private, "recipient-block-001", viewer.Subject, "BLOCK"); e != nil {
			t.Fatal(e)
		}
		if _, e = restarted.MessagingEntry(viewer, private.Subject); !errors.Is(e, ErrNotFound) {
			t.Fatal("reverse block leaked recipient", e)
		}
		if _, _, e = restarted.OpenConversation(viewer, "recipient-private-open-001", private.Subject); !errors.Is(e, ErrNotFound) {
			t.Fatal("replay bypassed live block", e)
		}
		if _, _, e = restarted.SendMessage(viewer, "recipient-after-block-001", c.ID, SendMessageRequest{Body: "Never sent after block"}); e == nil {
			t.Fatal("block allowed message")
		}
	})
	t.Run("keyset-stable-inserts-and-one-consensual-dialog", func(t *testing.T) {
		first, e := service.SearchRecipients(viewer, RecipientSearchRequest{Query: "neighbour", Limit: 1})
		if e != nil || first.NextCursor == "" {
			t.Fatal(first, e)
		}
		add(tenant, "IN", "neighbor_000_new", "Neighbour Earlier Insert", false)
		second, e := service.SearchRecipients(viewer, RecipientSearchRequest{Query: "neighbour", Limit: 1, Cursor: first.NextCursor})
		if e != nil || len(second.Items) != 1 || second.Items[0].ProfileID == first.Items[0].ProfileID {
			t.Fatal("insert shifted cursor backwards", second, e)
		}
		if _, e = service.SearchRecipients(public, RecipientSearchRequest{Query: "neighbour", Cursor: first.NextCursor}); !errors.Is(e, ErrInvalidRequest) {
			t.Fatal("cursor crossed requester", e)
		}
		results := make(chan Conversation, 8)
		errs := make(chan error, 8)
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				c, _, e := service.OpenConversation(viewer, "recipient-concurrent-"+uuid.NewString(), public.Subject)
				results <- c
				errs <- e
			}()
		}
		wg.Wait()
		close(results)
		close(errs)
		for e := range errs {
			if e != nil {
				t.Fatal(e)
			}
		}
		id := ""
		for c := range results {
			if id != "" && id != c.ID {
				t.Fatal("concurrent open created sibling dialogs")
			}
			id = c.ID
		}
		var count int
		if e = root.QueryRow(ctx, `SELECT count(*) FROM social.conversations WHERE tenant_id=$1 AND participant_ids @> ARRAY[$2::uuid,$3::uuid]`, tenant, viewer.Subject, public.Subject).Scan(&count); e != nil || count != 1 {
			t.Fatal(count, e)
		}
		exec(`UPDATE identity.identities SET disabled_at=$2 WHERE id=$1`, public.Subject, now)
		if _, e = service.MessagingEntry(viewer, public.Subject); !errors.Is(e, ErrNotFound) {
			t.Fatal("disabled target visible", e)
		}
		if _, _, e = service.OpenConversation(viewer, "recipient-disabled-001", public.Subject); !errors.Is(e, ErrNotFound) {
			t.Fatal("disabled target received new request", e)
		}
	})
	t.Run("search-result-does-not-authorize-later-open", func(t *testing.T) {
		stale := add(tenant, "IN", "stale_public", "Stale Public", false)
		if _, e := service.MessagingEntry(viewer, stale.Subject); e != nil {
			t.Fatal(e)
		}
		exec(`UPDATE social.profiles SET private=true WHERE identity_id=$1`, stale.Subject)
		if _, _, e := service.OpenConversation(viewer, "recipient-stale-private-001", stale.Subject); !errors.Is(e, ErrNotFound) {
			t.Fatal("stale search authorized private profile", e)
		}
		freshID := uuid.NewString()
		exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'fixture',$1,$3)`, freshID, tenant, now)
		fresh := Actor{TenantID: tenant, Country: "IN", Subject: freshID, Roles: []string{"CUSTOMER"}}
		if _, _, e := service.OpenConversation(fresh, "recipient-new-owner-001", pending.Subject); e != nil {
			t.Fatal(e)
		}
		var remainsPrivate bool
		if e := root.QueryRow(ctx, `SELECT private FROM social.profiles WHERE identity_id=$1`, freshID).Scan(&remainsPrivate); e != nil || !remainsPrivate {
			t.Fatal("opening message silently published own profile", remainsPrivate, e)
		}
	})
	t.Run("privacy-and-identity-revocation-serialize-before-open", func(t *testing.T) {
		for _, source := range []string{"privacy", "identity"} {
			t.Run(source, func(t *testing.T) {
				target := add(tenant, "IN", "race_"+source, "Race "+source, false)
				held, e := root.Begin(ctx)
				if e != nil {
					t.Fatal(e)
				}
				defer held.Rollback(ctx)
				var mutationPID int32
				if e = held.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&mutationPID); e != nil {
					t.Fatal(e)
				}
				q := `UPDATE social.profiles SET private=true WHERE identity_id=$1`
				if source == "identity" {
					q = `UPDATE identity.identities SET disabled_at=clock_timestamp() WHERE id=$1`
				}
				if _, e = held.Exec(ctx, q, target.Subject); e != nil {
					t.Fatal(e)
				}
				done := make(chan error, 1)
				go func() {
					_, _, e := service.OpenConversation(viewer, "recipient-revocation-"+source, target.Subject)
					done <- e
				}()
				blocked := false
				until := time.Now().Add(2 * time.Second)
				for time.Now().Before(until) {
					if e = root.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND pid<>pg_backend_pid() AND wait_event_type='Lock' AND $1=ANY(pg_blocking_pids(pid)))`, mutationPID).Scan(&blocked); e != nil {
						t.Fatal(e)
					}
					if blocked {
						break
					}
					time.Sleep(5 * time.Millisecond)
				}
				if !blocked {
					t.Fatal("request did not wait for current source mutation")
				}
				// Assert this actual request remains pending behind the held
				// source writer, regardless of shared/exclusive lock protocol.
				select {
				case e = <-done:
					t.Fatalf("request returned before source mutation committed: %v", e)
				default:
				}
				var beforeCommit int
				if e = root.QueryRow(ctx, `SELECT count(*) FROM social.conversations WHERE tenant_id=$1 AND participant_ids @> ARRAY[$2::uuid,$3::uuid]`, tenant, viewer.Subject, target.Subject).Scan(&beforeCommit); e != nil || beforeCommit != 0 {
					t.Fatalf("dialog before source commit: %d %v", beforeCommit, e)
				}
				if e = held.Commit(ctx); e != nil {
					t.Fatal(e)
				}
				select {
				case e = <-done:
					if !errors.Is(e, ErrNotFound) {
						t.Fatal("revoked source authorized request", e)
					}
				case <-time.After(3 * time.Second):
					t.Fatal("revocation/request locks did not finish")
				}
				var count int
				if e = root.QueryRow(ctx, `SELECT count(*) FROM social.conversations WHERE tenant_id=$1 AND participant_ids @> ARRAY[$2::uuid,$3::uuid]`, tenant, viewer.Subject, target.Subject).Scan(&count); e != nil || count != 0 {
					t.Fatal("revoked request created a dialog", count, e)
				}
			})
		}
	})
	t.Run("source-outage-fails-closed-and-index-rollback-recovery", func(t *testing.T) {
		exec(`REVOKE EXECUTE ON FUNCTION identity.social_messaging_allowed(text,text,text) FROM planext4u_social_runtime`)
		if e := service.Ready(ctx); !errors.Is(e, ErrRecipientDiscoveryUnavailable) {
			t.Fatal("ready ignored missing source privilege", e)
		}
		for _, operation := range []func() error{func() error {
			_, e := service.SearchRecipients(viewer, RecipientSearchRequest{Query: "neighbour"})
			return e
		}, func() error { _, e := service.MessagingEntry(viewer, pending.Subject); return e }, func() error {
			_, _, e := service.OpenConversation(viewer, "recipient-source-unavailable-001", pending.Subject)
			return e
		}} {
			if e := operation(); !errors.Is(e, ErrRecipientDiscoveryUnavailable) {
				t.Fatal("identity source outage failed open", e)
			}
		}
		exec(`GRANT EXECUTE ON FUNCTION identity.social_messaging_allowed(text,text,text) TO planext4u_social_runtime`)
		base := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
		if base == "" {
			base = "../../migrations"
		}
		for _, direction := range []string{"down", "up"} {
			b, e := os.ReadFile(filepath.Join(base, "social", "000010_recipient_discovery_indexes."+direction+".sql"))
			if e != nil {
				t.Fatal(e)
			}
			exec(string(b))
			e = service.Ready(ctx)
			if direction == "down" && !errors.Is(e, ErrRecipientDiscoveryUnavailable) || direction == "up" && e != nil {
				t.Fatal(direction, e)
			}
		}
		if _, e := service.SearchRecipients(viewer, RecipientSearchRequest{Query: "neighbour"}); e != nil {
			t.Fatal("paired source did not recover", e)
		}
	})
}
