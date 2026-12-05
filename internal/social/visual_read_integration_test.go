//go:build integration

package social

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
)

func TestPostgresSocialVisualReadsUseActualSealedAssetsAndLivePrivacy(t *testing.T) {
	dsn := os.Getenv("SOCIAL_VISUAL_DATABASE_TEST_URL")
	if dsn == "" {
		t.Skip("SOCIAL_VISUAL_DATABASE_TEST_URL is not set")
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
	runner, err := migrations.NewRunner(connection.Conn())
	if err != nil {
		t.Fatal(err)
	}
	if err = runner.Up(ctx, catalogue, "all"); err != nil {
		t.Fatal(err)
	}
	connection.Release()
	var ticks atomic.Int64
	ticks.Store(time.Now().UTC().UnixNano())
	clock := func() time.Time { return time.Unix(0, ticks.Load()).UTC() }
	tenant, owner, viewer, outsider := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	for _, subject := range []string{owner, viewer, outsider} {
		if _, err = pool.Exec(ctx, `INSERT INTO social.profiles(identity_id,tenant_id,country,handle,display_name,private,created_at,updated_at) VALUES($1,$2,'IN',$3,'Visual fixture member',false,$4,$4)`, subject, tenant, "visual_"+strings.ReplaceAll(subject, "-", "")[:12], clock()); err != nil {
			t.Fatal(err)
		}
	}
	actor := Actor{TenantID: tenant, Country: "IN", Subject: viewer, Roles: []string{"CUSTOMER"}}
	author := actor
	author.Subject = owner
	objects := &socialVisualObjects{values: map[string][]byte{}, types: map[string]string{}}
	repository, _ := media.NewPostgresRepository(pool)
	mediaService, err := media.NewService(repository, objects, objects, socialVisualScanner{}, time.Minute, clock)
	if err != nil {
		t.Fatal(err)
	}
	processor, err := media.NewVisualProcessor(objects, "", "")
	if err != nil {
		t.Fatal(err)
	}
	_ = mediaService.SetVisualProcessor(processor)
	readSigner, _ := media.NewPrivateReadSigner([]byte("social-visual-test-private-capability-key-32"), clock)
	mediaService.SetPrivateReadVerifier(readSigner)
	mediaHandler, _ := media.NewHandler(mediaService)
	server := httptest.NewServer(mediaHandler)
	defer server.Close()
	base, _ := url.Parse(server.URL)
	client := &http.Client{Timeout: 5 * time.Second}
	validator, _ := media.NewHTTPReferenceValidator(base, client)
	resolver, _ := media.NewHTTPPrivateReadResolver(base, client, readSigner)
	service, _ := NewPostgresService(pool, clock, nil)
	service.SetMediaValidator(validator)
	service.SetPrivateReadResolver(resolver)
	var encoded bytes.Buffer
	if err = png.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 3, 2))); err != nil {
		t.Fatal(err)
	}
	raw := append(encoded.Bytes(), []byte("PRIVATE_GPS_METADATA")...)
	createAsset := func(assetOwner string) media.Asset {
		t.Helper()
		digest := sha256.Sum256(raw)
		grant, err := mediaService.Presign(ctx, tenant, "IN", assetOwner, media.PresignRequest{Purpose: media.PurposeSocialImage, ContentType: "image/png", SizeBytes: int64(len(raw)), SHA256: hex.EncodeToString(digest[:])})
		if err != nil {
			t.Fatal(err)
		}
		objects.put(grant.Asset.ObjectKey, "image/png", raw)
		queued, err := mediaService.Complete(ctx, tenant, assetOwner, grant.Asset.ID)
		if err != nil || queued.State != media.StatePendingScan {
			t.Fatalf("unsafe synchronous completion: %+v %v", queued, err)
		}
		if count, err := mediaService.ProcessVisualJobs(ctx, 1); err != nil || count != 1 {
			t.Fatalf("actual image worker: %d %v", count, err)
		}
		asset, err := mediaService.Get(ctx, tenant, assetOwner, grant.Asset.ID)
		if err != nil || asset.VisualProcessingVersion != media.VisualProcessingVersion || asset.Width != 3 || asset.Height != 2 {
			t.Fatalf("actual sealed image: %+v %v", asset, err)
		}
		return asset
	}
	asset := createAsset(owner)
	postID := uuid.NewString()
	if _, err = pool.Exec(ctx, `INSERT INTO social.posts(id,tenant_id,country,author_identity_id,revision,body,media_asset_ids,status,ranking_version,created_at,updated_at) VALUES($1,$2,'IN',$3,1,'Actual private visual fixture',ARRAY[$4::uuid],'PUBLISHED','visual-v1',$5,$5)`, postID, tenant, owner, asset.ID, clock()); err != nil {
		t.Fatal(err)
	}
	value, err := service.ResolvePostMedia(actor, postID, asset.ID)
	if err != nil || value.Width != 3 || value.Height != 2 || value.ContentType != "image/png" || value.ExpiresAt.Sub(clock()) > time.Minute || !strings.HasPrefix(objects.lastKey(), asset.ObjectKey) {
		t.Fatalf("published visual presentation: %+v %v", value, err)
	}
	for _, other := range []Actor{{TenantID: uuid.NewString(), Country: "IN", Subject: viewer, Roles: []string{"CUSTOMER"}}, {TenantID: tenant, Country: "NG", Subject: viewer, Roles: []string{"CUSTOMER"}}, {TenantID: tenant, Country: "IN", Subject: viewer, Roles: []string{"VENDOR"}}} {
		if _, err = service.ResolvePostMedia(other, postID, asset.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("cross scope/role media: %+v %v", other, err)
		}
	}
	if _, err = service.ResolvePostMedia(actor, postID, uuid.NewString()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unbound asset read: %v", err)
	}
	if _, err = pool.Exec(ctx, `UPDATE social.profiles SET private=true WHERE identity_id=$1`, owner); err != nil {
		t.Fatal(err)
	}
	if _, err = service.ResolvePostMedia(actor, postID, asset.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("private author read without follow: %v", err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO social.follows(id,tenant_id,country,follower_identity_id,following_identity_id,status,created_at,updated_at) VALUES($5,$1,'IN',$2,$3,'ACCEPTED',$4,$4)`, tenant, viewer, owner, clock(), uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	if _, err = service.ResolvePostMedia(actor, postID, asset.ID); err != nil {
		t.Fatalf("accepted follower blocked: %v", err)
	}
	for _, pair := range [][2]string{{viewer, owner}, {owner, viewer}} {
		if _, err = pool.Exec(ctx, `INSERT INTO social.relationship_controls(tenant_id,country,actor_identity_id,target_identity_id,control,created_at) VALUES($1,'IN',$2,$3,'BLOCK',$4)`, tenant, pair[0], pair[1], clock()); err != nil {
			t.Fatal(err)
		}
		if _, err = service.ResolvePostMedia(actor, postID, asset.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("blocked visual read: %v", err)
		}
		if _, err = pool.Exec(ctx, `DELETE FROM social.relationship_controls WHERE tenant_id=$1`, tenant); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = pool.Exec(ctx, `DELETE FROM social.follows WHERE tenant_id=$1`, tenant); err != nil {
		t.Fatal(err)
	}
	if _, err = service.ResolvePostMedia(actor, postID, asset.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoked follower retained media: %v", err)
	}
	if _, err = pool.Exec(ctx, `UPDATE social.profiles SET private=false WHERE identity_id=$1`, owner); err != nil {
		t.Fatal(err)
	}
	// Recheck after remote signing closes a privacy-change race during resolve.
	service.SetPrivateReadResolver(socialVisualResolver{next: resolver, after: func() { _, _ = pool.Exec(ctx, `UPDATE social.profiles SET private=true WHERE identity_id=$1`, owner) }})
	if _, err = service.ResolvePostMedia(actor, postID, asset.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("in-flight privacy revocation leaked URL: %v", err)
	}
	service.SetPrivateReadResolver(resolver)
	_, _ = pool.Exec(ctx, `UPDATE social.profiles SET private=false WHERE identity_id=$1`, owner)
	for _, status := range []string{"PENDING_REVIEW", "REMOVED"} {
		_, _ = pool.Exec(ctx, `UPDATE social.posts SET status=$2 WHERE id=$1`, postID, status)
		if _, err = service.ResolvePostMedia(author, postID, asset.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unpublished owner media: %s %v", status, err)
		}
	}
	_, _ = pool.Exec(ctx, `UPDATE social.posts SET status='PUBLISHED' WHERE id=$1`, postID)
	foreignAsset := createAsset(outsider)
	_, _ = pool.Exec(ctx, `UPDATE social.posts SET media_asset_ids=ARRAY[$2::uuid] WHERE id=$1`, postID, foreignAsset.ID)
	if _, err = service.ResolvePostMedia(actor, postID, foreignAsset.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("post substituted foreign owner's media: %v", err)
	}
	_, _ = pool.Exec(ctx, `UPDATE social.posts SET media_asset_ids=ARRAY[$2::uuid] WHERE id=$1`, postID, asset.ID)
	jobID, storyID := uuid.NewString(), uuid.NewString()
	if _, err = pool.Exec(ctx, `INSERT INTO social.media_jobs(id,tenant_id,country,owner_identity_id,media_asset_id,kind,state,scan_status,blur_status,transcode_status,retention_until,created_at,updated_at) VALUES($1,$2,'IN',$3,$4,'IMAGE','READY','CLEAN','NOT_APPLICABLE','NOT_APPLICABLE',$5,$6,$6)`, jobID, tenant, owner, asset.ID, clock().Add(time.Hour), clock()); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO social.ephemeral_content(id,tenant_id,country,author_identity_id,media_job_id,kind,caption,status,expires_at,created_at) VALUES($1,$2,'IN',$3,$4,'STORY','Short-lived photo','PUBLISHED',$5,$6)`, storyID, tenant, owner, jobID, clock().Add(5*time.Second), clock()); err != nil {
		t.Fatal(err)
	}
	value, err = service.ResolveEphemeralMedia(actor, storyID)
	if err != nil || value.ExpiresAt.After(clock().Add(5*time.Second)) {
		t.Fatalf("story URL outlived source expiry: %+v %v", value, err)
	}
	ticks.Add(int64(6 * time.Second))
	if _, err = service.ResolveEphemeralMedia(actor, storyID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expired story media survived: %v", err)
	}
	_, _ = pool.Exec(ctx, `UPDATE social.ephemeral_content SET highlighted=true WHERE id=$1`, storyID)
	if _, err = service.ResolveEphemeralMedia(actor, storyID); err != nil {
		t.Fatalf("retained highlight unavailable: %v", err)
	}
	_, _ = pool.Exec(ctx, `UPDATE social.media_jobs SET state='QUARANTINED' WHERE id=$1`, jobID)
	if _, err = service.ResolveEphemeralMedia(actor, storyID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("quarantined story media survived: %v", err)
	}
	_, _ = pool.Exec(ctx, `UPDATE social.media_jobs SET state='READY',retention_until=$2 WHERE id=$1`, jobID, clock().Add(-time.Second))
	if _, err = service.ResolveEphemeralMedia(actor, storyID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("highlight outlived media retention: %v", err)
	}
	// Historical READY/raw records require explicit actual reprocessing.
	baseKey := "tenants/" + tenant + "/owners/" + owner + "/media/" + asset.ID
	objects.put(baseKey, "image/png", raw)
	rawHash := sha256.Sum256(raw)
	_, err = pool.Exec(ctx, `UPDATE media.assets SET object_key=$2,checksum_sha256=$3,size_bytes=$4,visual_processing_version=NULL,processing_source_sha256=NULL,processed_at=NULL,presentation_width=NULL,presentation_height=NULL WHERE id=$1`, asset.ID, baseKey, hex.EncodeToString(rawHash[:]), len(raw))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = service.ResolvePostMedia(actor, postID, asset.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unprocessed historical READY served: %v", err)
	}
	if _, err = mediaService.Complete(ctx, tenant, owner, asset.ID); err != nil {
		t.Fatal(err)
	}
	if count, err := mediaService.ProcessVisualJobs(ctx, 1); err != nil || count != 1 {
		t.Fatalf("legacy reprocess: %d %v", count, err)
	}
	if _, err = service.ResolvePostMedia(actor, postID, asset.ID); err != nil {
		t.Fatalf("actual legacy reprocess unavailable: %v", err)
	}
	if err = mediaService.Delete(ctx, tenant, owner, asset.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = service.ResolvePostMedia(actor, postID, asset.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted media still readable: %v", err)
	}
}

type socialVisualObjects struct {
	mu     sync.Mutex
	values map[string][]byte
	types  map[string]string
	last   string
}

func (s *socialVisualObjects) put(key, kind string, data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.values[key] = append([]byte(nil), data...)
	s.types[key] = kind
}
func (s *socialVisualObjects) Inspect(_ context.Context, key string) (media.ObjectMetadata, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, ok := s.values[key]
	if !ok {
		return media.ObjectMetadata{}, media.ErrNotFound
	}
	digest := sha256.Sum256(data)
	return media.ObjectMetadata{ContentType: s.types[key], SizeBytes: int64(len(data)), SHA256: hex.EncodeToString(digest[:])}, nil
}
func (s *socialVisualObjects) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.values, key)
	delete(s.types, key)
	return nil
}
func (s *socialVisualObjects) ReadForProcessing(_ context.Context, key string, max int64) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, ok := s.values[key]
	if !ok {
		return nil, media.ErrNotFound
	}
	if int64(len(data)) > max {
		return nil, media.ErrInvalidRequest
	}
	return append([]byte(nil), data...), nil
}
func (s *socialVisualObjects) ReplaceProcessed(_ context.Context, key, kind string, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if previous, ok := s.values[key]; ok {
		if !bytes.Equal(previous, data) || s.types[key] != kind {
			return media.ErrConflict
		}
		return nil
	}
	s.values[key] = append([]byte(nil), data...)
	s.types[key] = kind
	return nil
}
func (s *socialVisualObjects) PresignPut(context.Context, string, media.ObjectMetadata, time.Time) (string, map[string]string, error) {
	return "https://private.example.test/upload", map[string]string{}, nil
}
func (s *socialVisualObjects) Present(context.Context, string, string, time.Time) (string, error) {
	return "", media.ErrNotFound
}
func (s *socialVisualObjects) PresentPrivate(_ context.Context, key, _ string, _ time.Time) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.last = key
	return "https://private.example.test/read?key=" + url.QueryEscape(key), nil
}
func (s *socialVisualObjects) lastKey() string { s.mu.Lock(); defer s.mu.Unlock(); return s.last }

type socialVisualScanner struct{}

func (socialVisualScanner) Scan(context.Context, string) (media.ScanResult, error) {
	return media.ScanResult{Clean: true}, nil
}

type socialVisualResolver struct {
	next  media.PrivateReadResolver
	after func()
}

func (r socialVisualResolver) ResolvePrivateRead(ctx context.Context, claims media.PrivateReadClaims) (media.PrivatePresentation, error) {
	value, err := r.next.ResolvePrivateRead(ctx, claims)
	if r.after != nil {
		r.after()
	}
	return value, err
}
