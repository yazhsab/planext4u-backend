package media

import (
	"context"
	"errors"
	"github.com/google/uuid"
	"strings"
	"testing"
	"time"
)

func processingTestAsset() Asset {
	now := time.Now().UTC().Add(-time.Minute)
	tenant, id := uuid.NewString(), uuid.NewString()
	owner := "processing-owner"
	return Asset{ID: id, TenantID: tenant, Country: "IN", OwnerID: owner, ObjectKey: objectKey(tenant, owner, id), Purpose: PurposeSocialImage, ContentType: "image/jpeg", SizeBytes: 100, SHA256: strings.Repeat("a", 64), State: StatePendingUpload, CreatedAt: now, UploadExpiresAt: now.Add(time.Hour), Version: 1}
}
func readyProcessingTestAsset(current Asset) Asset {
	now := time.Now().UTC()
	value := cloneAsset(current)
	value.State = StateReady
	value.ReadyAt = &now
	value.ProcessedAt = &now
	value.Version++
	value.ContentType = "image/png"
	value.SizeBytes = 80
	value.SHA256 = strings.Repeat("b", 64)
	value.ObjectKey = objectKey(value.TenantID, value.OwnerID, value.ID) + "/" + VisualProcessingVersion + "/" + value.SHA256
	value.VisualProcessingVersion = VisualProcessingVersion
	value.Width = 120
	value.Height = 80
	return value
}
func TestMemoryProcessingQueuePreservesLeaseScopesAndSealedCompletion(t *testing.T) {
	ctx := context.Background()
	repo := NewMemoryRepository()
	asset := processingTestAsset()
	if err := repo.Create(ctx, asset); err != nil {
		t.Fatal(err)
	}
	queued, err := repo.QueueProcessing(ctx, asset)
	if err != nil || queued.Version != 2 || queued.ProcessingSourceSHA256 != asset.SHA256 {
		t.Fatalf("queue %+v %v", queued, err)
	}
	job, found, err := repo.ClaimProcessing(ctx)
	if err != nil || !found {
		t.Fatal(err)
	}
	duplicate, err := repo.QueueProcessing(ctx, asset)
	if err != nil || duplicate.Version != queued.Version {
		t.Fatalf("duplicate changed asset %+v %v", duplicate, err)
	}
	if _, found, err := repo.ClaimProcessing(ctx); err != nil || found {
		t.Fatalf("duplicate claimed active lease %v", err)
	}
	if err := repo.FinishProcessing(ctx, job, Asset{}, 0, true); !errors.Is(err, ErrConflict) {
		t.Fatalf("pending asset falsely complete: %v", err)
	}
	ready := readyProcessingTestAsset(queued)
	wrong := job
	wrong.OwnerID = "other-owner"
	if err := repo.FinishProcessing(ctx, wrong, ready, queued.Version, true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("scope bypass %v", err)
	}
	repo.mu.Lock()
	record := repo.processing[asset.ID]
	record.leaseUntil = time.Now().Add(-time.Second)
	repo.processing[asset.ID] = record
	repo.mu.Unlock()
	next, found, err := repo.ClaimProcessing(ctx)
	if err != nil || !found || next.Token == job.Token || next.Attempts != 2 {
		t.Fatalf("expired lease %+v %v", next, err)
	}
	if err := repo.FinishProcessing(ctx, job, ready, queued.Version, true); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale lease completed %v", err)
	}
	fake := ready
	fake.VisualProcessingVersion = ""
	if err := repo.FinishProcessing(ctx, next, fake, queued.Version, true); !errors.Is(err, ErrConflict) {
		t.Fatalf("unprocessed ready accepted %v", err)
	}
	if err := repo.FinishProcessing(ctx, next, ready, queued.Version, true); err != nil {
		t.Fatal(err)
	}
	again, err := repo.QueueProcessing(ctx, asset)
	if err != nil || again.Version != ready.Version || !sealedVisualAsset(again) {
		t.Fatalf("sealed asset requeued: %+v %v", again, err)
	}
	if _, found, err := repo.ClaimProcessing(ctx); err != nil || found {
		t.Fatalf("completed job reprocessed %v", err)
	}
}

func TestProcessingQueuePrivateSealPreservesOriginalSourceAndResourceBinding(t *testing.T) {
	ctx := context.Background()
	repo := NewMemoryRepository()
	asset := processingTestAsset()
	asset.Purpose = PurposeDeliveryPhoto
	asset.ResourceID = "delivery-task-001"
	if err := repo.Create(ctx, asset); err != nil {
		t.Fatal(err)
	}
	queued, err := repo.QueueProcessing(ctx, asset)
	if err != nil {
		t.Fatal(err)
	}
	job, found, err := repo.ClaimProcessing(ctx)
	if err != nil || !found {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	ready := queued
	ready.State = StateReady
	ready.Version++
	ready.ReadyAt = &now
	ready.ProcessedAt = &now
	ready.PrivateProcessingVersion = PrivateProcessingVersion
	ready.ObjectKey = objectKey(ready.TenantID, ready.OwnerID, ready.ID) + "/" + PrivateProcessingVersion + "/" + queued.ProcessingSourceSHA256
	ready.SHA256 = strings.Repeat("b", 64)
	wrong := ready
	wrong.ResourceID = "foreign-delivery"
	if err := repo.FinishProcessing(ctx, job, wrong, queued.Version, true); !errors.Is(err, ErrConflict) {
		t.Fatalf("private resource binding changed: %v", err)
	}
	wrong = ready
	wrong.ProcessingSourceSHA256 = strings.Repeat("c", 64)
	if err := repo.FinishProcessing(ctx, job, wrong, queued.Version, true); !errors.Is(err, ErrConflict) {
		t.Fatalf("original source checksum changed: %v", err)
	}
	if err := repo.FinishProcessing(ctx, job, ready, queued.Version, true); err != nil {
		t.Fatal(err)
	}
}

func TestProcessingDeletionPreservesWorkerLeaseAndUploadGrantDeadline(t *testing.T) {
	ctx := context.Background()
	repo := NewMemoryRepository()
	asset := processingTestAsset()
	if err := repo.Create(ctx, asset); err != nil {
		t.Fatal(err)
	}
	queued, err := repo.QueueProcessing(ctx, asset)
	if err != nil {
		t.Fatal(err)
	}
	job, found, err := repo.ClaimProcessing(ctx)
	if err != nil || !found {
		t.Fatal(err)
	}
	deleted, err := repo.QueueDeletion(ctx, asset.TenantID, asset.OwnerID, asset.ID)
	if err != nil || deleted.State != StateDeleted || deleted.Version != queued.Version+1 {
		t.Fatalf("tombstone %+v %v", deleted, err)
	}
	repeated, err := repo.QueueDeletion(ctx, asset.TenantID, asset.OwnerID, asset.ID)
	if err != nil || repeated.Version != deleted.Version {
		t.Fatalf("delete replay changed revision %+v %v", repeated, err)
	}
	if _, err = repo.Get(ctx, asset.TenantID, asset.OwnerID, asset.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("tombstone readable %v", err)
	}
	if record := repo.processing[asset.ID]; record.job.Token != job.Token || record.due.Before(asset.UploadExpiresAt) {
		t.Fatalf("active lease/deadline lost %+v", record)
	}
	wrong := job
	wrong.Country = "NG"
	if _, _, err = repo.DeletedProcessingAsset(ctx, wrong); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-country tombstone disclosed %v", err)
	}
	if _, deleted, err := repo.DeletedProcessingAsset(ctx, job); err != nil || !deleted {
		t.Fatalf("canonical tombstone missing %v", err)
	}
	if err = repo.FinishProcessing(ctx, job, Asset{}, 0, true); !errors.Is(err, ErrConflict) {
		t.Fatalf("cleanup acknowledged before upload expiry %v", err)
	}
	if err = repo.FinishProcessing(ctx, job, Asset{}, 0, false); err != nil {
		t.Fatal(err)
	}
	if record := repo.processing[asset.ID]; record.due.Before(asset.UploadExpiresAt) {
		t.Fatal("retry shortened upload deadline")
	}
	if _, found, err = repo.ClaimProcessing(ctx); err != nil || found {
		t.Fatalf("cleanup claimed before upload expiry %v", err)
	}
	// Model elapsed time without sleeping while preserving the tombstone itself.
	repo.mu.Lock()
	canonical := repo.assets[asset.ID]
	canonical.UploadExpiresAt = time.Now().Add(-time.Second)
	repo.assets[asset.ID] = canonical
	record := repo.processing[asset.ID]
	record.due = time.Now().Add(-time.Second)
	repo.processing[asset.ID] = record
	repo.mu.Unlock()
	cleanup, found, err := repo.ClaimProcessing(ctx)
	if err != nil || !found || cleanup.Token == job.Token {
		t.Fatalf("cleanup claim %+v %v", cleanup, err)
	}
	if err = repo.FinishProcessing(ctx, cleanup, Asset{}, 0, true); err != nil {
		t.Fatal(err)
	}
	// Non-processing purposes also require durable cleanup of their upload grant.
	other := processingTestAsset()
	other.Purpose = PurposeCatalogImage
	if err = repo.Create(ctx, other); err != nil {
		t.Fatal(err)
	}
	if _, err = repo.QueueDeletion(ctx, other.TenantID, other.OwnerID, other.ID); err != nil {
		t.Fatal(err)
	}
}
