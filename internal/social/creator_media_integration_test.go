//go:build integration

package social

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/media"
)

func TestPostgresCreatorMediaPlaybackProspectiveSubscribersAndPolicyAuthority(t *testing.T) {
	f := newCreatorFixture(t)
	f.policy.CreatorDailyPointsCap = 100
	f.policy.Rules = []CreatorRewardRule{{ID: uuid.NewString(), SourceKind: ContentPost, Metric: MetricView, UniqueActorThreshold: 1, Points: 10}, {ID: uuid.NewString(), SourceKind: ContentReel, Metric: MetricView, UniqueActorThreshold: 1, Points: 10}, {ID: uuid.NewString(), SourceKind: ContentReel, Metric: MetricLike, UniqueActorThreshold: 1, Points: 10}, {ID: uuid.NewString(), SourceKind: ContentCreator, Metric: MetricSubscriber, UniqueActorThreshold: 1, Points: 10}}
	// A follow created before a published conversion policy cannot later become a
	// new subscriber by retrying the old command or requesting a different key.
	plainPost := f.post()
	if _, _, e := f.s.Follow(f.actors[1], "before-governed-policy", f.creator.Subject); e != nil {
		t.Fatal(e)
	}
	f.publish()
	if _, _, e := f.s.EnrollCreatorRewards(f.ctx, f.creator, "enroll-media-creator", 0, true); e != nil {
		t.Fatal(e)
	}
	if _, _, e := f.s.Follow(f.actors[1], "after-policy-same-follow", f.creator.Subject); e != nil {
		t.Fatal(e)
	}
	var count int
	if e := f.pool.QueryRow(f.ctx, `SELECT count(*)FROM social.verified_interaction_events WHERE tenant_id=$1 AND metric='SUBSCRIBER_CONVERSION'`, f.tenant).Scan(&count); e != nil || count != 0 {
		t.Fatalf("historical subscriber converted %d %v", count, e)
	}
	raw, _ := json.Marshal(f.policy)
	preview, e := f.admin.PreviewRewardPolicy(f.ctx, f.tenant, "IN", f.policyID, raw)
	if e != nil || preview.Revision != 2 {
		t.Fatalf("preview %+v %v", preview, e)
	}
	changed := f.policy
	changed.Rules = append([]CreatorRewardRule{}, f.policy.Rules...)
	changed.Rules[0].Points++
	raw, _ = json.Marshal(changed)
	if _, e = f.admin.PreviewRewardPolicy(f.ctx, f.tenant, "IN", f.policyID, raw); !errors.Is(e, ErrConflict) {
		t.Fatalf("rule recycled %v", e)
	}
	unset := f.policy
	unset.SubscriberConversion = ""
	raw, _ = json.Marshal(unset)
	if _, e = f.admin.PreviewRewardPolicy(f.ctx, f.tenant, "IN", f.policyID, raw); !errors.Is(e, ErrInvalidRequest) {
		t.Fatalf("undefined subscriber mode %v", e)
	}
	// Actual owned media is uploaded, scanned, sanitized/transcoded and then
	// resolved through the media HTTP authority used by production social writes.
	objects := &socialVisualObjects{values: map[string][]byte{}, types: map[string]string{}}
	repo, _ := media.NewPostgresRepository(f.pool)
	ms, e := media.NewService(repo, objects, objects, socialVisualScanner{}, time.Minute, f.now)
	if e != nil {
		t.Fatal(e)
	}
	ffmpeg, e := exec.LookPath("ffmpeg")
	if e != nil {
		t.Fatal("actual ffmpeg required", e)
	}
	ffprobe, e := exec.LookPath("ffprobe")
	if e != nil {
		t.Fatal("actual ffprobe required", e)
	}
	processor, e := media.NewVisualProcessor(objects, ffmpeg, ffprobe)
	if e != nil {
		t.Fatal(e)
	}
	if e = ms.SetVisualProcessor(processor); e != nil {
		t.Fatal(e)
	}
	mh, _ := media.NewHandler(ms)
	server := httptest.NewServer(mh)
	defer server.Close()
	endpoint, _ := url.Parse(server.URL)
	validator, _ := media.NewHTTPReferenceValidator(endpoint, &http.Client{Timeout: 3 * time.Second})
	f.s.SetMediaValidator(validator)
	upload := func(purpose media.Purpose, kind string, raw []byte) (media.Asset, media.Asset) {
		t.Helper()
		sum := sha256.Sum256(raw)
		grant, e := ms.Presign(f.ctx, f.tenant, "IN", f.creator.Subject, media.PresignRequest{Purpose: purpose, ContentType: kind, SizeBytes: int64(len(raw)), SHA256: hex.EncodeToString(sum[:])})
		if e != nil {
			t.Fatal(e)
		}
		objects.put(grant.Asset.ObjectKey, kind, raw)
		queued, e := ms.Complete(f.ctx, f.tenant, f.creator.Subject, grant.Asset.ID)
		if e != nil {
			t.Fatal(e)
		}
		// Legacy READY flags alone cannot certify a sealed processed image/video.
		if _, e = f.pool.Exec(f.ctx, `INSERT INTO social.posts(id,tenant_id,country,author_identity_id,revision,body,media_asset_ids,status,ranking_version,created_at,updated_at)VALUES($1,$2,'IN',$3,1,'Unprocessed source is unavailable',ARRAY[$4::uuid],'PUBLISHED','test-ranking',$5,$5)`, uuid.NewString(), f.tenant, f.creator.Subject, queued.ID, f.now()); e != nil {
			t.Fatal(e)
		}
		if n, e := ms.ProcessVisualJobs(f.ctx, 1); e != nil || n != 1 {
			t.Fatalf("actual visual worker %d %v", n, e)
		}
		ready, e := ms.Get(f.ctx, f.tenant, f.creator.Subject, grant.Asset.ID)
		if e != nil || ready.State != media.StateReady || ready.ProcessedAt == nil {
			t.Fatalf("processed media %+v %v", ready, e)
		}
		return queued, ready
	}
	var pngBytes bytes.Buffer
	if e = png.Encode(&pngBytes, image.NewRGBA(image.Rect(0, 0, 4, 3))); e != nil {
		t.Fatal(e)
	}
	_, imageAsset := upload(media.PurposeSocialImage, "image/png", pngBytes.Bytes())
	photo, _, e := f.s.CreatePost(f.creator, "actual-photo-post", CreatePostRequest{Body: "Processed synthetic photo", MediaAssetIDs: []string{imageAsset.ID}})
	if e != nil {
		t.Fatal(e)
	}
	session, _, e := f.s.StartQualifiedView(f.ctx, f.actors[2], "photo-qualified-session", ContentPost, photo.ID)
	if e != nil {
		t.Fatal(e)
	}
	// Long background/gap does not count toward a contiguous foreground view.
	f.ticks.Store(time.Now().Add(10 * time.Second).UnixNano())
	out, e := f.s.PulseQualifiedView(f.ctx, f.actors[2], "photo-gap-pulse", session.ID, ViewPulse{Token: session.Token, Sequence: 1, Foreground: true})
	if e != nil || out.Qualified {
		t.Fatalf("gap qualified %+v %v", out, e)
	}
	f.ticks.Add(int64(1100 * time.Millisecond))
	out, e = f.s.PulseQualifiedView(f.ctx, f.actors[2], "photo-visible-pulse", session.ID, ViewPulse{Token: out.Session.Token, Sequence: 2, Foreground: true})
	if e != nil || !out.Qualified {
		t.Fatalf("photo foreground %+v %v", out, e)
	}
	// Source mutation after qualification must block the actual wallet append.
	if _, e = f.pool.Exec(f.ctx, `UPDATE media.assets SET version=version+1 WHERE id=$1`, imageAsset.ID); e != nil {
		t.Fatal(e)
	}
	f.drain()
	if f.balance() != 0 {
		t.Fatal("changed visual funded creator")
	}
	path := filepath.Join(t.TempDir(), "source.mp4")
	cmd := exec.CommandContext(f.ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-nostdin", "-y", "-f", "lavfi", "-i", "color=c=black:s=32x32:r=10", "-t", "3", "-c:v", "libx264", "-threads", "1", "-preset", "ultrafast", "-pix_fmt", "yuv420p", path)
	if output, e := cmd.CombinedOutput(); e != nil {
		t.Fatalf("actual test video %s %v", output, e)
	}
	videoBytes, e := os.ReadFile(path)
	if e != nil {
		t.Fatal(e)
	}
	_, videoAsset := upload(media.PurposeSocialVideo, "video/mp4", videoBytes)
	job, _, e := f.s.CreateMedia(f.creator, "actual-social-video-job", CreateMediaRequest{AssetID: videoAsset.ID, Kind: "VIDEO"})
	if e != nil {
		t.Fatal(e)
	}
	mod := f.actors[7]
	mod.Roles = []string{"MODERATOR"}
	mod.MFAVerified = true
	if _, _, e = f.s.ProcessMedia(mod, "actual-video-approval", job.ID, ProcessMediaRequest{Clean: true}); e != nil {
		t.Fatal(e)
	}
	reel, _, e := f.s.CreateEphemeral(f.creator, "actual-published-reel", CreateEphemeralRequest{Kind: ContentReel, MediaJobID: job.ID, Caption: "Synthetic processed video"})
	if e != nil {
		t.Fatal(e)
	}
	a := f.actors[3]
	vs, _, e := f.s.StartQualifiedView(f.ctx, a, "video-playback-session", ContentReel, reel.ID)
	if e != nil {
		t.Fatal(e)
	}
	f.ticks.Add(int64(1100 * time.Millisecond))
	paused, e := f.s.PulseQualifiedView(f.ctx, a, "video-paused-pulse", vs.ID, ViewPulse{Token: vs.Token, Sequence: 1, Foreground: true, Playing: false, PositionMS: 1100})
	if e != nil || paused.Qualified {
		t.Fatalf("paused qualified %+v %v", paused, e)
	}
	f.ticks.Add(int64(1100 * time.Millisecond))
	played, e := f.s.PulseQualifiedView(f.ctx, a, "video-played-pulse", vs.ID, ViewPulse{Token: paused.Session.Token, Sequence: 2, Foreground: true, Playing: true, PositionMS: 1100})
	if e != nil || played.Qualified {
		t.Fatalf("resume counted paused interval %+v %v", played, e)
	}
	f.ticks.Add(int64(1100 * time.Millisecond))
	played, e = f.s.PulseQualifiedView(f.ctx, a, "video-contiguous-play-pulse", vs.ID, ViewPulse{Token: played.Session.Token, Sequence: 3, Foreground: true, Playing: true, PositionMS: 2200})
	if e != nil || !played.Qualified {
		t.Fatalf("playing rejected %+v %v", played, e)
	}
	if _, _, e = f.s.RecordEphemeralInteraction(f.ctx, f.actors[4], "actual-reel-like", reel.ID, EphemeralInteractionRequest{Metric: MetricLike}); e != nil {
		t.Fatal(e)
	}
	f.drain()
	if f.balance() != 20 {
		t.Fatalf("reel actual awards %d", f.balance())
	}
	// Private follows record the original requester device at request time; the
	// creator's acceptance device never becomes the subscriber's attribution.
	if _, e = f.pool.Exec(f.ctx, `UPDATE social.profiles SET private=true WHERE identity_id=$1`, f.creator.Subject); e != nil {
		t.Fatal(e)
	}
	follow, _, e := f.s.Follow(f.actors[5], "private-follow-request", f.creator.Subject)
	if e != nil || follow.Status != "PENDING" {
		t.Fatalf("request %+v %v", follow, e)
	}
	if _, _, e = f.s.AcceptFollow(f.creator, "private-follow-accept", f.actors[5].Subject); e != nil {
		t.Fatal(e)
	}
	var hash, subject string
	if e = f.pool.QueryRow(f.ctx, `SELECT device_hash,actor_id::text FROM social.verified_interaction_events WHERE tenant_id=$1 AND metric='SUBSCRIBER_CONVERSION'`, f.tenant).Scan(&hash, &subject); e != nil || hash != deviceFingerprint(f.actors[5].DeviceReference) || subject != f.actors[5].Subject {
		t.Fatalf("requester attribution %s %s %v", hash, subject, e)
	}
	f.drain()
	if f.balance() != 30 {
		t.Fatalf("explicit accepted subscriber %d", f.balance())
	}
	_ = plainPost
}
