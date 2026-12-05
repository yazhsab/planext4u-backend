package media

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"
)

type cleanupTestObjects struct {
	*visualTestStore
	failCleanup bool
}

func (store *cleanupTestObjects) DeleteAssetObjects(_ context.Context, tenantID, ownerID, assetID string) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.failCleanup {
		store.failCleanup = false
		return ErrDependency
	}
	root := objectKey(tenantID, ownerID, assetID)
	for key := range store.objects {
		if key == root || strings.HasPrefix(key, root+"/") {
			delete(store.objects, key)
		}
	}
	return nil
}

type deletionRaceProcessor struct {
	store   *cleanupTestObjects
	entered chan struct{}
	release chan struct{}
}

func (processor *deletionRaceProcessor) ProcessVisual(ctx context.Context, source string, _ Purpose) (ProcessedVisual, error) {
	// Model a bounded codec that has already consumed the authorized source
	// before its owner deletes the asset, but writes its result afterwards.
	payload, err := processor.store.ReadForProcessing(ctx, source, 1000)
	if err != nil {
		return ProcessedVisual{}, err
	}
	close(processor.entered)
	select {
	case <-processor.release:
	case <-ctx.Done():
		return ProcessedVisual{}, ctx.Err()
	}
	digest := sha256.Sum256(payload)
	checksum := hex.EncodeToString(digest[:])
	target := source + "/" + VisualProcessingVersion + "/" + checksum
	if err = processor.store.ReplaceProcessed(ctx, target, "image/png", payload); err != nil {
		return ProcessedVisual{}, err
	}
	return ProcessedVisual{ObjectKey: target, ContentType: "image/png", Width: 2, Height: 3, SizeBytes: int64(len(payload)), SHA256: checksum}, nil
}

func TestProcessingDeletionPreventsInflightPublicationAndRecoversScopedCleanup(t *testing.T) {
	ctx := context.Background()
	repo := NewMemoryRepository()
	asset := processingTestAsset()
	// The upload grant has elapsed while a previously queued job is recovering.
	asset.CreatedAt, asset.UploadExpiresAt = time.Now().Add(-2*time.Hour), time.Now().Add(-time.Hour)
	payload := []byte("synthetic consumed image bytes")
	digest := sha256.Sum256(payload)
	asset.ContentType, asset.SizeBytes, asset.SHA256 = "image/png", int64(len(payload)), hex.EncodeToString(digest[:])
	if err := repo.Create(ctx, asset); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.QueueProcessing(ctx, asset); err != nil {
		t.Fatal(err)
	}
	neighbor := asset.ObjectKey + "-neighbor/visual-v1/preserve"
	objects := &cleanupTestObjects{visualTestStore: &visualTestStore{objects: map[string]visualTestObject{asset.ObjectKey: {data: payload, kind: "image/png"}, neighbor: {data: []byte("other asset"), kind: "image/png"}}}}
	service, err := NewService(repo, fakeSigner{}, objects, &fakeScanner{result: ScanResult{Clean: true}}, time.Minute, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	processor := &deletionRaceProcessor{store: objects, entered: make(chan struct{}), release: make(chan struct{})}
	_ = service.SetVisualProcessor(processor)
	finished := make(chan error, 1)
	go func() {
		_, err := service.ProcessVisualJobs(ctx, 1)
		finished <- err
	}()
	select {
	case <-processor.entered:
	case <-time.After(time.Second):
		t.Fatal("in-flight processing did not start")
	}
	if err = service.Delete(ctx, asset.TenantID, "other-owner", asset.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other owner deleted in-flight media: %v", err)
	}
	if err = service.Delete(ctx, asset.TenantID, asset.OwnerID, asset.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = service.Get(ctx, asset.TenantID, asset.OwnerID, asset.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted asset remained visible: %v", err)
	}
	close(processor.release)
	if err = <-finished; !errors.Is(err, ErrConflict) {
		t.Fatalf("in-flight worker published after tombstone: %v", err)
	}
	candidate := asset.ObjectKey + "/" + VisualProcessingVersion + "/" + asset.SHA256
	if _, err = objects.Inspect(ctx, candidate); err != nil {
		t.Fatal("race did not exercise a post-delete output write")
	}
	// Advance the expired claim as a restarted worker would after the bounded
	// codec lease. A failed object-store call must leave durable cleanup pending.
	repo.mu.Lock()
	record := repo.processing[asset.ID]
	record.leaseUntil = time.Now().Add(-time.Second)
	repo.processing[asset.ID] = record
	repo.mu.Unlock()
	objects.failCleanup = true
	if count, err := service.ProcessVisualJobs(ctx, 1); count != 0 || !errors.Is(err, ErrDependency) {
		t.Fatalf("failed cleanup was falsely acknowledged: count=%d err=%v", count, err)
	}
	if _, err = objects.Inspect(ctx, candidate); err != nil {
		t.Fatal("failed cleanup unexpectedly erased test race output")
	}
	repo.mu.Lock()
	record = repo.processing[asset.ID]
	record.due = time.Now().Add(-time.Second)
	repo.processing[asset.ID] = record
	repo.mu.Unlock()
	restarted, _ := NewService(repo, fakeSigner{}, objects, &fakeScanner{result: ScanResult{Clean: true}}, time.Minute, time.Now)
	if count, err := restarted.ProcessVisualJobs(ctx, 1); err != nil || count != 1 {
		t.Fatalf("restart did not finish scoped cleanup: %d %v", count, err)
	}
	if _, err = objects.Inspect(ctx, candidate); !errors.Is(err, ErrNotFound) {
		t.Fatalf("post-delete output survived durable cleanup: %v", err)
	}
	if _, err = objects.Inspect(ctx, neighbor); err != nil {
		t.Fatalf("cleanup removed neighboring asset: %v", err)
	}
	if _, found, err := repo.ClaimProcessing(ctx); err != nil || found {
		t.Fatalf("completed cleanup replayed: %v", err)
	}
}
