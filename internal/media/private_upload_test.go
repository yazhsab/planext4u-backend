package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

type processFunc func(context.Context, string, Purpose) error

func (f processFunc) Process(ctx context.Context, key string, purpose Purpose) error {
	return f(ctx, key, purpose)
}

func TestServiceCompletionEvidenceRequiresBookingBindingAndPrivateProcessing(t *testing.T) {
	service, objects, _ := newProcessingFixture(t)
	ctx := context.Background()
	body := []byte("synthetic service completion bytes")
	request := fixturePrivateRequest(PurposeServiceCompletion, "", "image/jpeg", body)
	if _, err := service.Presign(ctx, "tenant-synthetic", "IN", "service-provider", request); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("unbound completion accepted: %v", err)
	}
	request.ResourceID = "booking-001"
	request.ContentType = "application/pdf"
	if _, err := service.Presign(ctx, "tenant-synthetic", "IN", "service-provider", request); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("non-photo completion accepted: %v", err)
	}
	request.ContentType = "image/jpeg"
	grant, err := service.Presign(ctx, "tenant-synthetic", "IN", "service-provider", request)
	if err != nil {
		t.Fatal(err)
	}
	objects.putFixture(grant.Asset.ObjectKey, request.ContentType, body)
	if queued, err := service.Complete(ctx, "tenant-synthetic", "service-provider", grant.Asset.ID); err != nil || queued.State != StatePendingScan {
		t.Fatalf("completion did not queue: %+v %v", queued, err)
	}
	if _, err := service.ProcessVisualJobs(ctx, 1); !errors.Is(err, ErrDependency) {
		t.Fatalf("missing processor made evidence ready: %v", err)
	}
	service.processor = processFunc(func(_ context.Context, key string, purpose Purpose) error {
		if purpose != PurposeServiceCompletion {
			t.Fatal("wrong completion processor purpose")
		}
		objects.putFixture(key, "image/jpeg", []byte("processed private service photo"))
		return nil
	})
	processingRetryDue(t, service, grant.Asset.ID)
	asset := processFixtureReady(t, service, "tenant-synthetic", "service-provider", grant.Asset.ID)
	if asset.State != StateReady || !sealedPrivateAsset(asset) || asset.ResourceID != request.ResourceID || classification(asset.Purpose) != "CONFIDENTIAL" {
		t.Fatalf("completion evidence: %+v %v", asset, err)
	}
	if presentations, err := service.ResolvePresentations(ctx, "tenant-synthetic", "IN", []string{asset.ID}); err != nil || len(presentations.Items) != 0 {
		t.Fatalf("private completion photo became public: %+v %v", presentations, err)
	}
}

func TestPrivateUploadPurposesAndProcessing(t *testing.T) {
	service, objects, _ := newProcessingFixture(t)
	ctx := context.Background()
	for _, test := range []struct {
		purpose     Purpose
		contentType string
		size        int64
	}{
		{PurposeIdentityDocument, "application/pdf", 4096},
		{PurposeSocialImage, "image/jpeg", 4096},
		{PurposeSocialVideo, "video/mp4", 100 << 20},
		{PurposeSocialVoice, "audio/mp4", 4096},
		{PurposeClassifiedImage, "image/webp", 4096},
		{PurposeDeliverySignature, "image/png", 4096},
	} {
		request := PresignRequest{Purpose: test.purpose, ContentType: test.contentType, SizeBytes: test.size, SHA256: strings.Repeat("a", 64)}
		if test.purpose == PurposeDeliverySignature {
			request.ResourceID = "delivery-task-001"
		}
		if _, err := service.Presign(ctx, "tenant-synthetic", "IN", "owner-a", request); err != nil {
			t.Fatalf("%s: %v", test.purpose, err)
		}
	}
	body := []byte("synthetic delivery photo bytes")
	request := fixturePrivateRequest(PurposeDeliveryPhoto, "task-001", "image/jpeg", body)
	grant, err := service.Presign(ctx, "tenant-synthetic", "IN", "owner-a", request)
	if err != nil {
		t.Fatal(err)
	}
	objects.putFixture(grant.Asset.ObjectKey, request.ContentType, body)
	if queued, err := service.Complete(ctx, "tenant-synthetic", "owner-a", grant.Asset.ID); err != nil || queued.State != StatePendingScan {
		t.Fatalf("photo did not queue %+v %v", queued, err)
	}
	if _, err := service.ProcessVisualJobs(ctx, 1); !errors.Is(err, ErrDependency) {
		t.Fatalf("raw photo became ready without processor: %v", err)
	}
	asset, err := service.Get(ctx, "tenant-synthetic", "owner-a", grant.Asset.ID)
	if err != nil || asset.State != StatePendingScan {
		t.Fatalf("asset=%+v err=%v", asset, err)
	}
	service.processor = processFunc(func(_ context.Context, key string, purpose Purpose) error {
		if purpose != PurposeDeliveryPhoto {
			t.Fatal("wrong processor purpose")
		}
		objects.putFixture(key, "image/jpeg", []byte("processed private delivery photo"))
		return nil
	})
	processingRetryDue(t, service, grant.Asset.ID)
	asset = processFixtureReady(t, service, "tenant-synthetic", "owner-a", grant.Asset.ID)
	if asset.State != StateReady || !sealedPrivateAsset(asset) || asset.ResourceID != "task-001" {
		t.Fatalf("processed=%+v err=%v", asset, err)
	}
	request.ResourceID = ""
	if _, err := service.Presign(ctx, "tenant-synthetic", "IN", "owner-a", request); !errors.Is(err, ErrInvalidRequest) {
		t.Fatal("unbound delivery photo accepted")
	}
	request.Purpose, request.ContentType = PurposeIdentityDocument, "video/mp4"
	if _, err := service.Presign(ctx, "tenant-synthetic", "IN", "owner-a", request); !errors.Is(err, ErrInvalidRequest) {
		t.Fatal("video accepted as KYC document")
	}
}

func TestPrivateReferenceAuthorityRejectsWrongOwnerCountryPurposeStateAndTask(t *testing.T) {
	service, objects, _, _ := mediaFixture(t)
	request := PresignRequest{Purpose: PurposeDeliverySignature, ResourceID: "task-001", ContentType: "image/png", SizeBytes: 4096, SHA256: strings.Repeat("a", 64)}
	grant, err := service.Presign(context.Background(), "tenant-synthetic", "IN", "owner-a", request)
	if err != nil {
		t.Fatal(err)
	}
	handler, _ := NewHandler(service)
	server := httptest.NewServer(handler)
	defer server.Close()
	base, _ := url.Parse(server.URL)
	validator, _ := NewHTTPReferenceValidator(base, &http.Client{Timeout: time.Second})
	check := func(owner, country string, purpose Purpose, task string) error {
		return validator.Validate(context.Background(), "tenant-synthetic", country, owner, grant.Asset.ID, purpose, task)
	}
	if err := check("owner-a", "IN", PurposeDeliverySignature, "task-001"); err == nil {
		t.Fatal("pending upload accepted")
	}
	objects.metadata[grant.Asset.ObjectKey] = ObjectMetadata{ContentType: request.ContentType, SizeBytes: request.SizeBytes, SHA256: request.SHA256}
	if _, err := service.Complete(context.Background(), "tenant-synthetic", "owner-a", grant.Asset.ID); err != nil {
		t.Fatal(err)
	}
	if err := check("owner-a", "IN", PurposeDeliverySignature, "task-001"); err != nil {
		t.Fatal(err)
	}
	for _, check := range []func() error{
		func() error { return check("owner-b", "IN", PurposeDeliverySignature, "task-001") },
		func() error { return check("owner-a", "NG", PurposeDeliverySignature, "task-001") },
		func() error { return check("owner-a", "IN", PurposeDeliveryPhoto, "task-001") },
		func() error { return check("owner-a", "IN", PurposeDeliverySignature, "task-002") },
	} {
		if check() == nil {
			t.Fatal("invalid private reference accepted")
		}
	}
	if err := ValidatePrivateReference(context.Background(), nil, "tenant-synthetic", "IN", "owner-a", grant.Asset.ID, PurposeDeliverySignature); !errors.Is(err, ErrDependency) {
		t.Fatal("missing authority did not fail closed")
	}
}

// Test processors cross the same durable worker boundary as the runtime. Bodies
// and checksums are real fixture bytes; only the external attestation is doubled.
type processingFixtureObjects struct {
	*fakeObjects
	bodies map[string][]byte
}

func newProcessingFixture(t *testing.T) (*Service, *processingFixtureObjects, *time.Time) {
	t.Helper()
	service, objects, _, now := mediaFixture(t)
	store := &processingFixtureObjects{fakeObjects: objects, bodies: map[string][]byte{}}
	service.objects = store
	return service, store, now
}
func (store *processingFixtureObjects) putFixture(key, contentType string, body []byte) ObjectMetadata {
	sum := sha256.Sum256(body)
	metadata := ObjectMetadata{ContentType: contentType, SizeBytes: int64(len(body)), SHA256: hex.EncodeToString(sum[:])}
	store.bodies[key] = append([]byte(nil), body...)
	store.metadata[key] = metadata
	return metadata
}
func (store *processingFixtureObjects) ReadForProcessing(ctx context.Context, key string, limit int64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	body, ok := store.bodies[key]
	if !ok {
		return nil, ErrNotFound
	}
	if int64(len(body)) > limit {
		return nil, ErrInvalidRequest
	}
	return append([]byte(nil), body...), nil
}
func (store *processingFixtureObjects) ReplaceProcessed(ctx context.Context, key, contentType string, body []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if previous, ok := store.bodies[key]; ok && !bytes.Equal(previous, body) {
		return ErrConflict
	}
	store.putFixture(key, contentType, body)
	return nil
}
func fixturePrivateRequest(purpose Purpose, resourceID, contentType string, body []byte) PresignRequest {
	sum := sha256.Sum256(body)
	return PresignRequest{Purpose: purpose, ResourceID: resourceID, ContentType: contentType, SizeBytes: int64(len(body)), SHA256: hex.EncodeToString(sum[:])}
}
func processingRetryDue(t *testing.T, service *Service, id string) {
	t.Helper()
	repo := service.repository.(*MemoryRepository)
	repo.mu.Lock()
	defer repo.mu.Unlock()
	record := repo.processing[id]
	record.due = time.Now().Add(-time.Second)
	repo.processing[id] = record
}
func processFixtureReady(t *testing.T, service *Service, tenant, owner, id string) Asset {
	t.Helper()
	if count, err := service.ProcessVisualJobs(t.Context(), 1); err != nil || count != 1 {
		t.Fatalf("worker count=%d err=%v", count, err)
	}
	asset, err := service.Get(t.Context(), tenant, owner, id)
	if err != nil || asset.State != StateReady {
		t.Fatalf("actual processed asset: %+v %v", asset, err)
	}
	return asset
}
