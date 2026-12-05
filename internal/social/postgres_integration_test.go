//go:build integration

package social

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

const (
	socialTenantOne    = "13000000-0000-4000-8000-000000000001"
	socialTenantTwo    = "13000000-0000-4000-8000-000000000002"
	socialMemberOne    = "23000000-0000-4000-8000-000000000001"
	socialMemberTwo    = "23000000-0000-4000-8000-000000000002"
	socialMemberThree  = "23000000-0000-4000-8000-000000000003"
	socialModeratorOne = "33000000-0000-4000-8000-000000000001"
	socialModeratorTwo = "33000000-0000-4000-8000-000000000002"
	socialAssetOne     = "43000000-0000-4000-8000-000000000001"
	socialAssetTwo     = "43000000-0000-4000-8000-000000000002"
)

type recordedRewarder struct {
	mu     sync.Mutex
	events []string
}

func (rewarder *recordedRewarder) RewardEngagement(_ wallet.Scope, _ string, reference, _ string, _ int64, _ time.Time) (wallet.LedgerEntry, bool, error) {
	rewarder.mu.Lock()
	defer rewarder.mu.Unlock()
	rewarder.events = append(rewarder.events, reference)
	return wallet.LedgerEntry{ID: uuid.NewString()}, false, nil
}

func TestPostgresSocialDurabilityPrivacyConcurrencyRewardsAndRetention(t *testing.T) {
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
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(ctx, `CREATE SCHEMA social`); err != nil {
		t.Fatalf("social integration requires an empty disposable database: %v", err)
	}
	t.Cleanup(func() {
		cleanup, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		if _, err := pool.Exec(cleanup, `DROP SCHEMA social CASCADE`); err != nil {
			t.Errorf("drop owned social fixture: %v", err)
		}
	})
	for _, path := range []string{"../../migrations/platform/000006_phase5_roles.up.sql", "../../migrations/platform/000008_admin_roles.up.sql", "../../migrations/social/000001_social_trust.up.sql", "../../migrations/social/000002_engagement_media_messaging.up.sql", "../../migrations/social/000003_durable_social_runtime.up.sql", "../../migrations/social/000004_shares_reward_leases_admin_grant.up.sql", "../../migrations/social/000005_pending_publications.up.sql", "../../migrations/social/000006_encrypted_call_relay.up.sql", "../../migrations/social/000007_pending_voice_messages.up.sql", "../../migrations/social/000008_collection_follow_reads.up.sql", "../../migrations/social/000009_owner_profile_privacy.up.sql"} {
		migration, readErr := os.ReadFile(path)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if _, applyErr := pool.Exec(ctx, string(migration)); applyErr != nil {
			t.Fatalf("apply %s: %v", path, applyErr)
		}
	}
	now := time.Date(2026, 8, 31, 12, 0, 0, 0, time.UTC)
	_, err = pool.Exec(ctx, `INSERT INTO social.policies (tenant_id,country,version,ranking_model,review_terms,story_ttl_seconds,reel_ttl_seconds,media_retention_seconds,presence_ttl_seconds,call_ttl_seconds,like_reward_points,follow_reward_points,share_reward_points,reward_expiry_seconds,updated_at)
		VALUES ($1,'IN','social-v1','socio-feed-v1',ARRAY['manual-review'],86400,2592000,2592000,120,120,10,20,15,31536000,$2)`, socialTenantOne, now)
	if err != nil {
		t.Fatal(err)
	}
	_, err = pool.Exec(ctx, `INSERT INTO social.profiles (identity_id,tenant_id,country,handle,display_name,private,created_at,updated_at) VALUES
		($3,$1,'IN','member_one','Member One',false,$2,$2),
		($4,$1,'IN','member_two','Member Two',false,$2,$2),
		($5,$1,'IN','member_three','Member Three',true,$2,$2),
		($6,$1,'IN','moderator_one','Moderator One',false,$2,$2),
		($7,$1,'IN','moderator_two','Moderator Two',false,$2,$2)`, socialTenantOne, now, socialMemberOne, socialMemberTwo, socialMemberThree, socialModeratorOne, socialModeratorTwo)
	if err != nil {
		t.Fatal(err)
	}
	rewarder := &recordedRewarder{}
	service, err := NewPostgresService(pool, func() time.Time { return now }, rewarder)
	if service != nil {
		service.SetMediaValidator(domainTestMediaAuthority{})
		if err := service.SetCallRelayKey(relayFixtureKey()); err != nil {
			t.Fatal(err)
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	one := Actor{TenantID: socialTenantOne, Country: "IN", Subject: socialMemberOne, DeviceReference: "device-social-one", Roles: []string{"CUSTOMER"}}
	two := Actor{TenantID: socialTenantOne, Country: "IN", Subject: socialMemberTwo, DeviceReference: "device-social-two", Roles: []string{"CUSTOMER"}}
	three := Actor{TenantID: socialTenantOne, Country: "IN", Subject: socialMemberThree, Roles: []string{"CUSTOMER"}}
	moderatorOne := Actor{TenantID: socialTenantOne, Country: "IN", Subject: socialModeratorOne, Roles: []string{"MODERATOR"}, MFAVerified: true}
	moderatorTwo := Actor{TenantID: socialTenantOne, Country: "IN", Subject: socialModeratorTwo, Roles: []string{"CONTENT_ADMIN"}, MFAVerified: true}

	postRequest := CreatePostRequest{Body: "A durable #Chennai neighbourhood update"}
	post, replay, err := service.CreatePost(one, "social-post-create-0001", postRequest)
	if err != nil || replay || post.Status != PostPublished {
		t.Fatalf("post=%#v replay=%t err=%v", post, replay, err)
	}
	restarted, err := NewPostgresService(pool, func() time.Time { return now }, rewarder)
	if restarted != nil {
		restarted.SetMediaValidator(domainTestMediaAuthority{})
		if err := restarted.SetCallRelayKey(relayFixtureKey()); err != nil {
			t.Fatal(err)
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	postReplay, replay, err := restarted.CreatePost(one, "social-post-create-0001", postRequest)
	if err != nil || !replay || postReplay.ID != post.ID {
		t.Fatalf("post replay=%#v replay=%t err=%v", postReplay, replay, err)
	}
	if visible, err := restarted.Post(two, post.ID); err != nil || visible.ID != post.ID {
		t.Fatalf("post visibility=%#v err=%v", visible, err)
	}

	results := make(chan struct {
		post   Post
		replay bool
		err    error
	}, 2)
	for range 2 {
		go func() {
			value, replayed, likeErr := restarted.SetLike(two, "social-like-concurrent-0001", post.ID, post.Revision, true)
			results <- struct {
				post   Post
				replay bool
				err    error
			}{value, replayed, likeErr}
		}()
	}
	replays := 0
	for range 2 {
		result := <-results
		if result.err != nil || result.post.LikeCount != 1 {
			t.Fatalf("concurrent like=%#v err=%v", result.post, result.err)
		}
		if result.replay {
			replays++
		}
	}
	if replays != 1 {
		t.Fatalf("like replays=%d", replays)
	}
	rewardResults := make(chan struct {
		processed int
		err       error
	}, 2)
	for range 2 {
		go func() {
			processed, processErr := restarted.ProcessRewards(ctx, 20)
			rewardResults <- struct {
				processed int
				err       error
			}{processed: processed, err: processErr}
		}()
	}
	processedRewards := 0
	for range 2 {
		result := <-rewardResults
		if result.err != nil {
			t.Fatal(result.err)
		}
		processedRewards += result.processed
	}
	if processedRewards != 1 {
		t.Fatalf("concurrent rewards processed=%d", processedRewards)
	}
	shared, replay, err := restarted.SharePost(two, "social-share-0001", post.ID, ShareRequest{Channel: "LINK"})
	if err != nil || replay || shared.ShareCount != 1 {
		t.Fatalf("share=%#v replay=%t err=%v", shared, replay, err)
	}
	shared, replay, err = restarted.SharePost(two, "social-share-0001", post.ID, ShareRequest{Channel: "LINK"})
	if err != nil || !replay || shared.ShareCount != 1 {
		t.Fatalf("share replay=%#v replay=%t err=%v", shared, replay, err)
	}
	if processed, err := restarted.ProcessRewards(ctx, 20); err != nil || processed != 1 {
		t.Fatalf("share rewards processed=%d err=%v", processed, err)
	}

	follow, replay, err := restarted.Follow(one, "social-follow-private-0001", three.Subject)
	if err != nil || replay || follow.Status != "PENDING" {
		t.Fatalf("follow=%#v replay=%t err=%v", follow, replay, err)
	}
	if _, _, err := restarted.AcceptFollow(three, "social-follow-accept-0001", one.Subject); err != nil {
		t.Fatal(err)
	}
	if processed, err := restarted.ProcessRewards(ctx, 20); err != nil || processed != 1 {
		t.Fatalf("follow rewards processed=%d err=%v", processed, err)
	}

	comment, _, err := restarted.CreateComment(two, "social-comment-create-0001", post.ID, CreateCommentRequest{Body: "Useful neighbourhood update"})
	if err != nil || comment.Depth != 0 {
		t.Fatalf("comment=%#v err=%v", comment, err)
	}
	report, _, err := restarted.ReportPost(two, "social-report-create-0001", post.ID, ReportRequest{Reason: "SPAM", Details: "Repeated commercial promotion content"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := restarted.Moderate(moderatorOne, "social-report-moderate-0001", report.ID, ModerationDecisionRequest{Decision: "DISMISS", Note: "Content complies with the published policy"}); err != nil {
		t.Fatal(err)
	}

	restarted.SetMediaValidator(domainMediaValidatorFunc(func(context.Context, string, string, string, string, media.Purpose, ...string) error {
		return media.ErrNotFound
	}))
	if _, _, err := restarted.CreateMedia(one, "social-media-create-0001", CreateMediaRequest{AssetID: socialAssetOne, Kind: "IMAGE"}); !errors.Is(err, media.ErrNotFound) {
		t.Fatalf("unowned social upload accepted: %v", err)
	}
	restarted.SetMediaValidator(domainTestMediaAuthority{})
	if err := restarted.SetCallRelayKey(relayFixtureKey()); err != nil {
		t.Fatal(err)
	}
	rejected, _, err := restarted.CreateMedia(one, "social-media-create-0001", CreateMediaRequest{AssetID: socialAssetOne, Kind: "IMAGE"})
	if err != nil {
		t.Fatal(err)
	}
	rejected, _, err = restarted.ProcessMedia(moderatorOne, "social-media-process-0001", rejected.ID, ProcessMediaRequest{Clean: false})
	if err != nil || rejected.State != MediaRejected {
		t.Fatalf("rejected=%#v err=%v", rejected, err)
	}
	if _, _, err := restarted.AppealMedia(one, "social-media-appeal-0001", rejected.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := restarted.DecideMediaAppeal(moderatorOne, "social-media-appeal-decision-01", rejected.ID, AppealDecisionRequest{Approve: true, Note: "Independent review is required here"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("same moderator appeal err=%v", err)
	}
	approved, _, err := restarted.DecideMediaAppeal(moderatorTwo, "social-media-appeal-decision-02", rejected.ID, AppealDecisionRequest{Approve: true, Note: "Independent review confirms safe media"})
	if err != nil || approved.State != MediaReady {
		t.Fatalf("approved=%#v err=%v", approved, err)
	}
	story, _, err := restarted.CreateEphemeral(one, "social-story-create-0001", CreateEphemeralRequest{Kind: "STORY", MediaJobID: approved.ID, Caption: "Local update"})
	if err != nil {
		t.Fatal(err)
	}
	// The ephemeral projection joins social.media_jobs.media_asset_id; assert the
	// owning asset is resolved on both the write-back and the listing paths.
	if story.MediaAssetID != socialAssetOne || story.MediaJobID != approved.ID {
		t.Fatalf("story=%#v", story)
	}
	stories, err := restarted.Ephemeral(one)
	if err != nil || len(stories) != 1 || stories[0].ID != story.ID || stories[0].MediaAssetID != socialAssetOne {
		t.Fatalf("stories=%#v err=%v", stories, err)
	}
	collection, _, err := restarted.CreateCollection(one, "social-collection-create-01", "Local favourites")
	if err != nil {
		t.Fatal(err)
	}
	collection, _, err = restarted.SetCollectionPost(one, "social-collection-post-0001", collection.ID, post.ID, true)
	if err != nil || len(collection.PostIDs) != 1 {
		t.Fatalf("collection=%#v err=%v", collection, err)
	}

	conversation, _, err := restarted.OpenConversation(one, "social-conversation-open-01", two.Subject)
	if err != nil || conversation.Status != "REQUESTED" {
		t.Fatalf("conversation=%#v err=%v", conversation, err)
	}
	conversation, _, err = restarted.AcceptConversation(two, "social-conversation-accept-01", conversation.ID)
	if err != nil || conversation.Status != "ACCEPTED" {
		t.Fatalf("accept conversation=%#v err=%v", conversation, err)
	}
	voice, _, err := restarted.CreateMedia(one, "social-voice-create-000001", CreateMediaRequest{AssetID: socialAssetTwo, Kind: "VOICE"})
	if err != nil {
		t.Fatal(err)
	}
	message, _, err := restarted.SendMessage(one, "social-message-send-000001", conversation.ID, SendMessageRequest{Body: "Durable voice note", VoiceMediaID: voice.ID})
	if err != nil || message.Status != "PENDING_REVIEW" {
		t.Fatalf("pending voice: %+v %v", message, err)
	}
	if hidden, err := restarted.Messages(two, conversation.ID); err != nil || len(hidden) != 0 {
		t.Fatalf("unapproved voice visible to recipient: %+v %v", hidden, err)
	}
	if own, err := restarted.Messages(one, conversation.ID); err != nil || len(own) != 1 || own[0].Status != "PENDING_REVIEW" {
		t.Fatalf("sender pending receipt missing: %+v %v", own, err)
	}
	voice, _, err = restarted.ProcessMedia(moderatorOne, "social-voice-process-00001", voice.ID, ProcessMediaRequest{Clean: true})
	if err != nil {
		t.Fatal(err)
	}
	restartedAgain, _ := NewPostgresService(pool, func() time.Time { return now }, rewarder)
	if restartedAgain != nil {
		restartedAgain.SetMediaValidator(domainTestMediaAuthority{})
		if err := restartedAgain.SetCallRelayKey(relayFixtureKey()); err != nil {
			t.Fatal(err)
		}
		restartedAgain.SetCallICEProvider(fixtureICEProvider{})
	}
	messages, err := restartedAgain.Messages(two, conversation.ID)
	if err != nil || len(messages) != 1 || messages[0].ID != message.ID {
		t.Fatalf("messages=%#v err=%v", messages, err)
	}
	voiceResolver := &voiceResolverFixture{}
	restartedAgain.SetPrivateReadResolver(voiceResolver)
	resolved, err := restartedAgain.ResolveVoiceMessage(two, conversation.ID, message.ID)
	if err != nil || resolved.AssetID != socialAssetTwo || len(voiceResolver.claims) != 1 || voiceResolver.claims[0].OwnerID != one.Subject || voiceResolver.claims[0].RequesterID != two.Subject {
		t.Fatalf("recipient playback: %+v %+v %v", resolved, voiceResolver.claims, err)
	}
	for _, other := range []Actor{three, {TenantID: socialTenantTwo, Country: "IN", Subject: two.Subject, Roles: []string{"CUSTOMER"}}, {TenantID: socialTenantOne, Country: "NG", Subject: two.Subject, Roles: []string{"CUSTOMER"}}} {
		if _, err := restartedAgain.ResolveVoiceMessage(other, conversation.ID, message.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unrelated playback: %v", err)
		}
	}
	if _, err = pool.Exec(ctx, `INSERT INTO social.relationship_controls (tenant_id,country,actor_identity_id,target_identity_id,control,created_at) VALUES ($1,'IN',$2,$3,'BLOCK',$4)`, socialTenantOne, two.Subject, one.Subject, now); err != nil {
		t.Fatal(err)
	}
	if _, err := restartedAgain.ResolveVoiceMessage(one, conversation.ID, message.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("blocked sender playback: %v", err)
	}
	if _, err := restartedAgain.ResolveVoiceMessage(two, conversation.ID, message.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("blocked recipient playback: %v", err)
	}
	if _, err = pool.Exec(ctx, `DELETE FROM social.relationship_controls WHERE tenant_id=$1 AND country='IN' AND actor_identity_id=$2 AND target_identity_id=$3 AND control='BLOCK'`, socialTenantOne, two.Subject, one.Subject); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `UPDATE social.media_jobs SET retention_until=$1 WHERE id=$2`, now.Add(-time.Second), voice.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := restartedAgain.ResolveVoiceMessage(two, conversation.ID, message.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expired message playback: %v", err)
	}
	if _, err = pool.Exec(ctx, `UPDATE social.media_jobs SET retention_until=$1 WHERE id=$2`, voice.RetentionUntil, voice.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := restartedAgain.SetPresence(two, PresenceRequest{State: "ONLINE"}); err != nil {
		t.Fatal(err)
	}
	presence, err := restartedAgain.Presence(one, two.Subject)
	if err != nil || presence.State != "ONLINE" {
		t.Fatalf("presence=%#v err=%v", presence, err)
	}
	call, _, err := restartedAgain.CreateCall(one, "social-call-create-000001", conversation.ID, "VIDEO")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := restartedAgain.SignalCallWithKey(two, call.ID, "answer-before-offer-key-001", SignalRequest{Type: "ANSWER", Payload: "private-answer"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("answer before offer: %v", err)
	}
	if _, err := restartedAgain.SignalCallWithKey(two, call.ID, "callee-forged-offer-key-01", SignalRequest{Type: "OFFER", Payload: "private-offer"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("callee forged offer: %v", err)
	}
	call, err = restartedAgain.SignalCallWithKey(one, call.ID, "caller-offer-command-00001", SignalRequest{Type: "OFFER", Payload: "v=0\r\na=ice-pwd:private-offer"})
	if err != nil {
		t.Fatal(err)
	}
	incoming, err := restartedAgain.IncomingCalls(two)
	if err != nil || !incoming.CallingAvailable || len(incoming.Items) != 1 || incoming.Items[0].ID != call.ID {
		t.Fatalf("incoming calls: %+v %v", incoming, err)
	}
	offers, err := restartedAgain.CallSignals(two, call.ID, "0")
	if err != nil || len(offers.Items) != 1 || offers.Items[0].Payload != "v=0\r\na=ice-pwd:private-offer" || offers.NextCursor != "1" {
		t.Fatalf("recipient offer: %+v %v", offers, err)
	}
	own, err := restartedAgain.CallSignals(one, call.ID, "0")
	if err != nil || len(own.Items) != 0 {
		t.Fatalf("own signal echoed: %+v %v", own, err)
	}
	call, err = restartedAgain.SignalCallWithKey(two, call.ID, "callee-answer-command-0001", SignalRequest{Type: "ANSWER", Payload: "private-answer"})
	if err != nil || call.Status != "ANSWERED" || call.SignalCount != 2 {
		t.Fatalf("call=%#v err=%v", call, err)
	}
	repeated, err := restartedAgain.SignalCallWithKey(two, call.ID, "callee-answer-command-0001", SignalRequest{Type: "ANSWER", Payload: "private-answer"})
	if err != nil || repeated.SignalCount != 2 {
		t.Fatalf("duplicate answer: %+v %v", repeated, err)
	}
	if _, err := restartedAgain.SignalCallWithKey(two, call.ID, "callee-answer-command-0001", SignalRequest{Type: "ANSWER", Payload: "altered-answer"}); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("mutated answer replay: %v", err)
	}
	replies, err := restartedAgain.CallSignals(one, call.ID, "0")
	if err != nil || len(replies.Items) != 1 || replies.Items[0].Type != "ANSWER" {
		t.Fatalf("caller answer: %+v %v", replies, err)
	}
	if _, err := restartedAgain.CallSignals(three, call.ID, "0"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("nonparticipant read signals: %v", err)
	}
	cross := two
	cross.TenantID = socialTenantTwo
	if _, err := restartedAgain.CallSignals(cross, call.ID, "0"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-tenant signals: %v", err)
	}
	var plaintext bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM social.call_relay_messages WHERE position(convert_to('private-offer','UTF8') in ciphertext)>0)`).Scan(&plaintext); err != nil || plaintext {
		t.Fatalf("clear SDP persisted: %v %v", plaintext, err)
	}

	ice, err := restartedAgain.CallICEConfig(two, call.ID)
	if err != nil || ice.TransportPolicy != "relay" || len(ice.ICEServers) != 1 || !ice.ExpiresAt.After(now) {
		t.Fatalf("scoped ephemeral ICE: %v", err)
	}
	var digestOnly string
	if err := pool.QueryRow(ctx, `SELECT payload_fingerprint FROM social.call_relay_messages WHERE call_id=$1 ORDER BY sequence LIMIT 1`, call.ID).Scan(&digestOnly); err != nil || digestOnly == "opaque-sdp-answer" || len(digestOnly) != 64 {
		t.Fatalf("signal digest=%q err=%v", digestOnly, err)
	}

	if _, err := pool.Exec(ctx, `UPDATE social.call_sessions SET signal_count=255,relay_receipts=(SELECT jsonb_object_agg('fixture-receipt-'||i::text,repeat('a',64)) FROM generate_series(1,512) i) WHERE id=$1`, call.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := restartedAgain.SignalCallWithKey(one, call.ID, "call-over-signal-budget-01", SignalRequest{Type: "ICE", Payload: "candidate-last-slot"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("nonterminal signal consumed final END slot: %v", err)
	}
	last, err := restartedAgain.SignalCallWithKey(one, call.ID, "call-relay-end-command-01", SignalRequest{Type: "END"})
	if err != nil || last.Status != "ENDED" || last.SignalCount != 256 {
		t.Fatal(err)
	}
	ended, err := restartedAgain.CallSignals(two, call.ID, "0")
	if err != nil || len(ended.Items) != 1 || ended.Items[0].Type != "END" || ended.Items[0].Sequence != 256 {
		t.Fatalf("end retained private SDP: %+v %v", ended, err)
	}
	if fresh, _, err := restartedAgain.CreateCall(one, "call-after-hangup-command1", conversation.ID, "AUDIO"); err != nil || fresh.ID == call.ID || fresh.Status != "RINGING" {
		t.Fatalf("cannot call after terminal budget cleanup: %+v %v", fresh, err)
	}
	if _, _, err := restartedAgain.SetRelationship(two, "call-relay-block-key-001", one.Subject, "BLOCK"); err != nil {
		t.Fatal(err)
	}
	if _, err := restartedAgain.CallSignals(one, call.ID, "0"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("blocked peer read signals: %v", err)
	}
	if incoming, err := restartedAgain.IncomingCalls(two); err != nil || !incoming.CallingAvailable || len(incoming.Items) != 0 {
		t.Fatalf("blocked incoming call remained visible: %v", err)
	}
	if _, _, err := restartedAgain.SetRelationship(two, "call-relay-unblock-key-01", one.Subject, "NONE"); err != nil {
		t.Fatal(err)
	}
	if _, err := restartedAgain.CallSignals(one, call.ID, "0"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unblock silently restored call consent: %v", err)
	}
	requestedAgain, _, err := restartedAgain.OpenConversation(one, "conversation-consent-again01", two.Subject)
	if err != nil || requestedAgain.ID != conversation.ID || requestedAgain.Status != "REQUESTED" || requestedAgain.RequestedBy != one.Subject {
		t.Fatalf("re-request after unblock: %+v %v", requestedAgain, err)
	}
	if _, _, err := restartedAgain.CreateCall(one, "conversation-pending-call01", conversation.ID, "AUDIO"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("pending consent allowed calling: %v", err)
	}
	if _, _, err := restartedAgain.AcceptConversation(one, "conversation-self-accept01", conversation.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("requester self accepted: %v", err)
	}
	if accepted, _, err := restartedAgain.AcceptConversation(two, "conversation-consent-accept01", conversation.ID); err != nil || accepted.Status != "ACCEPTED" {
		t.Fatalf("fresh consent: %+v %v", accepted, err)
	}

	now = now.Add(25 * time.Hour)
	if count, err := restartedAgain.PurgeCallRelay(ctx, 100); err != nil || count != 1 {
		t.Fatalf("relay expiry purge: %d %v", count, err)
	}
	if count, err := restartedAgain.PurgeExpired(moderatorOne); err != nil || count != 1 {
		t.Fatalf("purge=%d err=%v story=%s", count, err, story.ID)
	}
	wrongTenant := Actor{TenantID: socialTenantTwo, Country: "IN", Subject: socialMemberOne, Roles: []string{"CUSTOMER"}}
	if _, err := restartedAgain.Post(wrongTenant, post.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-tenant post err=%v", err)
	}
	var posts, messagesCount, calls, signals, rewards, replaysCount int
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM social.posts),(SELECT count(*) FROM social.direct_messages),(SELECT count(*) FROM social.call_sessions),(SELECT count(*) FROM social.call_relay_messages),(SELECT count(*) FROM social.reward_events),(SELECT count(*) FROM social.idempotency_records)`).Scan(&posts, &messagesCount, &calls, &signals, &rewards, &replaysCount); err != nil {
		t.Fatal(err)
	}
	if posts != 1 || messagesCount != 1 || calls != 2 || signals != 0 || rewards != 3 || replaysCount < 15 {
		t.Fatalf("rows posts=%d messages=%d calls=%d signals=%d rewards=%d replays=%d", posts, messagesCount, calls, signals, rewards, replaysCount)
	}
	pendingMedia, _, err := restartedAgain.CreateMedia(one, "social-pending-media-001", CreateMediaRequest{AssetID: socialAssetOne, Kind: "IMAGE"})
	if err != nil {
		t.Fatal(err)
	}
	pending, _, err := restartedAgain.CreateEphemeral(one, "social-pending-story-001", CreateEphemeralRequest{Kind: "STORY", MediaJobID: pendingMedia.ID, Caption: "Persist until review"})
	if err != nil || pending.Status != "PENDING_REVIEW" {
		t.Fatalf("pending=%+v err=%v", pending, err)
	}
	before, err := restartedAgain.Ephemeral(one)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range before {
		if item.ID == pending.ID {
			t.Fatal("unreviewed story was published")
		}
	}
	if _, _, err := restartedAgain.ProcessMedia(moderatorOne, "social-pending-approve-001", pendingMedia.ID, ProcessMediaRequest{Clean: true}); err != nil {
		t.Fatal(err)
	}
	published, err := restartedAgain.Ephemeral(one)
	if err != nil || len(published) != 1 || published[0].ID != pending.ID || published[0].Status != "PUBLISHED" {
		t.Fatalf("published=%+v err=%v", published, err)
	}

}
