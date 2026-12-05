//go:build integration

package social

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPostgresAvatarRequiresActualOwnedProcessedImageAndCurrentPrivacy(t *testing.T) {
	dsn := os.Getenv("SOCIAL_AVATAR_DATABASE_TEST_URL")
	if dsn == "" {
		t.Skip("SOCIAL_AVATAR_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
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
	clock := func() time.Time { return now }
	repository, _ := media.NewPostgresRepository(pool)
	objects := &avatarActualObjects{bytes: map[string][]byte{}, types: map[string]string{}}
	signer := &avatarActualSigner{}
	mediaService, err := media.NewService(repository, signer, objects, avatarCleanScanner{}, 15*time.Minute, clock)
	if err != nil {
		t.Fatal(err)
	}
	if err = mediaService.SetVisualProcessor(avatarImageProcessor{objects}); err != nil {
		t.Fatal(err)
	}
	readSigner, _ := media.NewPrivateReadSigner([]byte(strings.Repeat("a", 32)), clock)
	mediaService.SetPrivateReadVerifier(readSigner)
	mediaHandler, _ := media.NewHandler(mediaService)
	server := httptest.NewServer(mediaHandler)
	defer server.Close()
	endpoint, _ := url.Parse(server.URL)
	client := &http.Client{Timeout: 3 * time.Second}
	validator, _ := media.NewHTTPReferenceValidator(endpoint, client)
	resolver, _ := media.NewHTTPPrivateReadResolver(endpoint, client, readSigner)
	service, _ := NewPostgresService(pool, clock, nil)
	service.SetMediaValidator(validator)
	service.SetPrivateReadResolver(resolver)
	owner := Actor{TenantID: uuid.NewString(), Country: "IN", Subject: uuid.NewString(), Roles: []string{"CUSTOMER"}}
	viewer := owner
	viewer.Subject = uuid.NewString()
	for _, actor := range []Actor{owner, viewer} {
		if _, err = pool.Exec(ctx, `INSERT INTO social.profiles(identity_id,tenant_id,country,handle,display_name,private,created_at,updated_at) VALUES($1,$2,'IN',$3,'Avatar fixture customer',true,$4,$4)`, actor.Subject, actor.TenantID, "avatar_"+strings.ReplaceAll(actor.Subject, "-", "")[:12], now); err != nil {
			t.Fatal(err)
		}
	}
	current, err := service.OwnProfile(owner)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = service.OwnProfile(viewer); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO social.policies(tenant_id,country,version,ranking_model,story_ttl_seconds,reel_ttl_seconds,media_retention_seconds,presence_ttl_seconds,call_ttl_seconds,updated_at) VALUES($1,'IN','avatar-v1','avatar-v1',86400,2592000,2592000,120,120,$2)`, owner.TenantID, now); err != nil {
		t.Fatal(err)
	}
	var imageBytes bytes.Buffer
	if err = png.Encode(&imageBytes, image.NewRGBA(image.Rect(0, 0, 7, 5))); err != nil {
		t.Fatal(err)
	}
	payload := imageBytes.Bytes()
	digest := sha256.Sum256(payload)
	create := func(actor Actor) media.UploadGrant {
		grant, err := mediaService.Presign(ctx, actor.TenantID, actor.Country, actor.Subject, media.PresignRequest{Purpose: media.PurposeAvatar, ContentType: "image/png", SizeBytes: int64(len(payload)), SHA256: hex.EncodeToString(digest[:])})
		if err != nil {
			t.Fatal(err)
		}
		objects.put(grant.Asset.ObjectKey, "image/png", payload)
		return grant
	}
	grant := create(owner)
	private := true
	request := OwnerProfileRequest{DisplayName: "Avatar owner", Bio: "Private profile", Private: &private, AvatarAssetID: &grant.Asset.ID}
	if _, _, err = service.UpdateOwnProfile(owner, "avatar-before-processed-001", current.Revision, request); err == nil {
		t.Fatal("unprocessed avatar was bound")
	}
	complete := func(actor Actor, grant media.UploadGrant) media.Asset {
		if _, err := mediaService.Complete(ctx, actor.TenantID, actor.Subject, grant.Asset.ID); err != nil {
			t.Fatal(err)
		}
		if count, err := mediaService.ProcessVisualJobs(ctx, 10); err != nil || count < 1 {
			t.Fatalf("actual image worker %d %v", count, err)
		}
		asset, err := mediaService.Get(ctx, actor.TenantID, actor.Subject, grant.Asset.ID)
		if err != nil || asset.State != media.StateReady || asset.ProcessedAt == nil || asset.VisualProcessingVersion != "visual-v1" || asset.Width != 7 || asset.Height != 5 {
			t.Fatalf("actual processed receipt %+v %v", asset, err)
		}
		return asset
	}
	ready := complete(owner, grant)
	foreign := create(viewer)
	complete(viewer, foreign)
	wrong := request
	wrong.AvatarAssetID = &foreign.Asset.ID
	if _, _, err = service.UpdateOwnProfile(owner, "avatar-other-owner-001", current.Revision, wrong); err == nil {
		t.Fatal("another customer's processed image was bound")
	}
	current, _, err = service.UpdateOwnProfile(owner, "avatar-owned-bind-0001", current.Revision, request)
	if err != nil || current.AvatarAssetID != ready.ID {
		t.Fatalf("owned avatar bind %+v %v", current, err)
	}
	if _, err = service.ResolveAvatar(ctx, viewer, owner.Subject, ready.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("private avatar leaked before accepted follow %v", err)
	}
	follow, _, err := service.Follow(viewer, "avatar-private-follow-01", owner.Subject)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = service.AcceptFollowRequest(owner, "avatar-private-accept-01", viewer.Subject, follow.ID); err != nil {
		t.Fatal(err)
	}
	view, err := service.ResolveAvatar(ctx, viewer, owner.Subject, ready.ID)
	if err != nil || view.AssetID != ready.ID || view.Width != 7 || view.Height != 5 || view.ExpiresAt.After(now.Add(time.Minute)) {
		t.Fatalf("scoped avatar presentation %+v %v", view, err)
	}
	if signer.lastKey != ready.ObjectKey || !strings.Contains(signer.lastKey, "/visual-v1/") {
		t.Fatal("read signed raw upload instead of sanitized object")
	}
	other := viewer
	other.Country = "GH"
	if _, err = service.ResolveAvatar(ctx, other, owner.Subject, ready.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("country avatar scope leaked %v", err)
	}
	if _, err = service.ResolveAvatar(ctx, viewer, owner.Subject, foreign.Asset.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("asset substitution leaked %v", err)
	}
	var once sync.Once
	service.SetPrivateReadResolver(avatarRevokeResolver{base: resolver, after: func() {
		once.Do(func() {
			if _, _, err := service.SetRelationship(owner, "avatar-revoke-during-read", viewer.Subject, "BLOCK"); err != nil {
				t.Error(err)
			}
		})
	}})
	if value, err := service.ResolveAvatar(ctx, viewer, owner.Subject, ready.ID); !errors.Is(err, ErrNotFound) || value.URL != "" {
		t.Fatalf("revoke during signer request leaked %+v %v", value, err)
	}
	service.SetPrivateReadResolver(resolver)
	if _, err = service.ResolveAvatar(ctx, viewer, owner.Subject, ready.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("blocked avatar leaked %v", err)
	}
	if _, err = service.ResolveAvatar(ctx, owner, owner.Subject, ready.ID); err != nil {
		t.Fatalf("owner cannot view own private avatar %v", err)
	}
	claims := media.PrivateReadClaims{TenantID: owner.TenantID, Country: owner.Country, OwnerID: owner.Subject, RequesterID: owner.Subject, AssetID: ready.ID, Purpose: media.PurposeAvatar, ProfileID: owner.Subject, ExpiresAt: now.Add(time.Minute).Unix()}
	token, err := readSigner.Issue(claims)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = mediaService.ResolvePrivatePresentation(ctx, owner.TenantID, owner.Country, owner.Subject, token); err != nil {
		t.Fatal(err)
	}
	now = now.Add(61 * time.Second)
	if _, err = mediaService.ResolvePrivatePresentation(ctx, owner.TenantID, owner.Country, owner.Subject, token); !errors.Is(err, media.ErrNotFound) {
		t.Fatalf("expired avatar token remained readable %v", err)
	}
	if err = mediaService.Delete(ctx, owner.TenantID, owner.Subject, ready.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = service.ResolveAvatar(ctx, owner, owner.Subject, ready.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted image remained accessible %v", err)
	}
}

type avatarActualObjects struct {
	mu    sync.Mutex
	bytes map[string][]byte
	types map[string]string
}

func (o *avatarActualObjects) put(key, kind string, payload []byte) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.bytes[key] = append([]byte{}, payload...)
	o.types[key] = kind
}
func (o *avatarActualObjects) Inspect(_ context.Context, key string) (media.ObjectMetadata, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	payload, ok := o.bytes[key]
	if !ok {
		return media.ObjectMetadata{}, media.ErrNotFound
	}
	digest := sha256.Sum256(payload)
	return media.ObjectMetadata{ContentType: o.types[key], SizeBytes: int64(len(payload)), SHA256: hex.EncodeToString(digest[:])}, nil
}
func (o *avatarActualObjects) Delete(_ context.Context, key string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	delete(o.bytes, key)
	delete(o.types, key)
	return nil
}
func (o *avatarActualObjects) ReadForProcessing(_ context.Context, key string, max int64) ([]byte, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	payload, ok := o.bytes[key]
	if !ok || int64(len(payload)) > max {
		return nil, media.ErrNotFound
	}
	return append([]byte{}, payload...), nil
}
func (o *avatarActualObjects) ReplaceProcessed(_ context.Context, key, kind string, payload []byte) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if previous, ok := o.bytes[key]; ok && !bytes.Equal(previous, payload) {
		return media.ErrConflict
	}
	o.bytes[key] = append([]byte{}, payload...)
	o.types[key] = kind
	return nil
}

type avatarImageProcessor struct{ store media.ProcessingObjectStore }

func (p avatarImageProcessor) ProcessVisual(ctx context.Context, key string, purpose media.Purpose) (media.ProcessedVisual, error) {
	return media.ProcessPrivateImage(ctx, p.store, key, purpose)
}

type avatarCleanScanner struct{}

func (avatarCleanScanner) Scan(context.Context, string) (media.ScanResult, error) {
	return media.ScanResult{Clean: true}, nil
}

type avatarActualSigner struct{ lastKey string }

func (*avatarActualSigner) PresignPut(context.Context, string, media.ObjectMetadata, time.Time) (string, map[string]string, error) {
	return "https://objects.example.test/opaque-upload", map[string]string{}, nil
}
func (*avatarActualSigner) Present(context.Context, string, string, time.Time) (string, error) {
	return "", media.ErrInvalidRequest
}
func (s *avatarActualSigner) PresentPrivate(_ context.Context, key, _ string, _ time.Time) (string, error) {
	s.lastKey = key
	return "https://objects.example.test/opaque-avatar?signature=fixture", nil
}

type avatarRevokeResolver struct {
	base  media.PrivateReadResolver
	after func()
}

func (r avatarRevokeResolver) ResolvePrivateRead(ctx context.Context, claims media.PrivateReadClaims) (media.PrivatePresentation, error) {
	value, err := r.base.ResolvePrivateRead(ctx, claims)
	if err == nil {
		r.after()
	}
	return value, err
}
