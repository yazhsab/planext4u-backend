//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
	"github.com/yazhsab/planext4u-backend/internal/mediawriterfence"
)

type approvedPhotoLeaseFixture struct {
	request      mediaerasurejournal.PhotoPendingRecoveryRequest
	asset        media.Asset
	held, denied bool
	checks       int
}

func (l *approvedPhotoLeaseFixture) PendingRequest(context.Context) (mediaerasurejournal.PhotoPendingRecoveryRequest, error) {
	return l.request, nil
}
func (l *approvedPhotoLeaseFixture) check(ctx context.Context) error {
	l.checks++
	if !l.held || l.denied {
		return errRestoreBlocked
	}
	return ctx.Err()
}
func (l *approvedPhotoLeaseFixture) WithPhotoPendingRecoveryDatabaseAuthorization(ctx context.Context, request mediaerasurejournal.PhotoPendingRecoveryRequest, _ string, apply func(context.Context, func(context.Context) error) error) error {
	if request != l.request {
		return errRestoreBlocked
	}
	l.held = true
	defer func() { l.held = false }()
	return apply(ctx, l.check)
}
func (l *approvedPhotoLeaseFixture) WithPhotoProviderRecoveryDatabaseAuthorization(ctx context.Context, request media.PhotoBundleRecoveryRequest, expected mediaerasurejournal.CheckpointRef,
	resolve media.ReadPhotoRestoreRecoveryProtectedPending, apply func(context.Context, media.PhotoRestoreRecoveryDatabaseAuthorization) error) error {
	l.held = true
	defer func() { l.held = false }()
	prior, fresh, err := resolve(ctx, l.request, expected)
	if err != nil || request.OriginalPendingSHA256 != prior.SHA256 || request.PendingSHA256 != fresh.SHA256 || request.RestoreID != l.request.Pin.RestoreID {
		return errRestoreBlocked
	}
	return apply(ctx, media.PhotoRestoreRecoveryDatabaseAuthorization{Pin: l.request.Pin, OriginalPending: prior, Pending: fresh, Asset: l.asset,
		OriginalMetadata: media.ObjectMetadata{ContentType: "image/png", SizeBytes: 9, SHA256: prior.Pending.Anchor.ProviderSHA256},
		Cutoff:           fresh.Pending.CutoffAt, AttemptSHA256: strings.Repeat("9", 64), LeaseUntil: time.Now().UTC().Add(90 * time.Second), CheckDatabaseAuthority: l.check})
}

type approvedPhotoStorageFunc func(context.Context, media.PhotoBundleRecoveryRequest) (string, error)

func (f approvedPhotoStorageFunc) RecoverPhotoBundle(ctx context.Context, request media.PhotoBundleRecoveryRequest) (string, error) {
	return f(ctx, request)
}

func (f approvedPhotoStorageFunc) RecoverHistoricalPhotoBundle(context.Context, media.PhotoBundleRecoveryRequest) (string, error) {
	return "", errRestoreBlocked
}

type approvedPhotoObserverFunc func(context.Context, mediaerasurejournal.PendingReceipt) (mediaerasurejournal.Verified, error)

func (f approvedPhotoObserverFunc) VerifyPendingPhotoBundleRestore(ctx context.Context, p mediaerasurejournal.PendingReceipt) (mediaerasurejournal.Verified, error) {
	return f(ctx, p)
}

type approvedPhotoInventoryFunc func(context.Context, media.PhotoBundleRecoveryRequest, media.PhotoBundleRecoveryAuthority) (media.PhotoRecoveryInventory, error)

func (f approvedPhotoInventoryFunc) InspectPhotoBundleRecovery(ctx context.Context, r media.PhotoBundleRecoveryRequest,
	authority media.PhotoBundleRecoveryAuthority) (media.PhotoRecoveryInventory, error) {
	return f(ctx, r, authority)
}

func TestApprovedPhotoRecoveryPhasesAreDisabledWithoutExplicitPhotoFlag(t *testing.T) {
	for _, phase := range []string{"prepare-photo-recovery", "describe-photo-recovery", "inspect-photo-recovery", "erase-photo-recovery", "erase-history-photo-recovery", "verify-photo-recovery", "reconcile-photo-recovery", "adopt-photo-recovery"} {
		var out, diagnostic bytes.Buffer
		if code := run(t.Context(), []string{phase}, func(k string) string {
			if strings.HasSuffix(k, "ORIGINAL_RECOVERY_ENABLED") {
				return "true"
			}
			return ""
		}, &out, &diagnostic, nil); code != 2 || out.Len() != 0 || !strings.Contains(diagnostic.String(), "fresh photo recovery is disabled") {
			t.Fatal("signature enablement admitted a photo phase", phase, code, diagnostic.String())
		}
	}
}

func TestApprovedPhotoRecoveryOperatorPreservesExactPhasesAndCompletionFence(t *testing.T) {
	f := photoFixtureSource(t, false, false)
	source, err := openPhotoPinnedSource(t.Context(), f.config)
	if err != nil {
		t.Fatal(err)
	}
	head, err := source.store.PinnedLatest(t.Context(), f.pin)
	if err != nil {
		t.Fatal(err)
	}
	inventory, err := source.journal.Reconcile(t.Context(), source.config.maxFiles, head, f.pin.Checkpoint, source.verifier)
	if err != nil || len(inventory.Assets) != 1 {
		t.Fatal(err)
	}
	prior := inventory.Assets[0].Approvals[0].Pending
	source.close()
	candidate := prior.Pending
	candidate.ApprovalChangeID = "change-" + strings.Repeat("b", 64)
	candidate.PolicyRevision++
	candidate.AuthorizedAt = time.Now().UTC()
	candidate.EvidenceID = uuid.NewString()
	request := mediaerasurejournal.PhotoPendingRecoveryRequest{Pin: f.pin, PriorLookup: prior.Pending.Lookup(), PriorPendingSHA256: prior.SHA256, ReservationSHA256: strings.Repeat("a", 64), Candidate: candidate}
	if !request.Valid() {
		t.Fatal("invalid controlled owner request")
	}
	anchor := candidate.Anchor
	ready := anchor.LastRetainedAt
	lease := &approvedPhotoLeaseFixture{request: request, asset: media.Asset{ID: anchor.Scope.AssetID, TenantID: anchor.Scope.TenantID, Country: "IN", OwnerID: anchor.Scope.SubjectID, ResourceID: anchor.ResourceID,
		Purpose: media.PurposeDeliveryPhoto, State: media.StateDeleted, Version: 4, ContentType: "image/png", SizeBytes: 9, SHA256: anchor.PhotoBundle.DerivedSHA256,
		ProcessingSourceSHA256: anchor.ProviderSHA256, PrivateProcessingVersion: media.PrivateProcessingVersion, CreatedAt: ready.Add(-time.Hour), ReadyAt: &ready, ProcessedAt: &ready, UploadExpiresAt: anchor.UploadExpiresAt}}
	lease.asset.ObjectKey = f.binding.KeyPrefix + anchor.Scope.SubjectID + "/media/" + anchor.Scope.AssetID + "/" + media.PrivateProcessingVersion + "/" + anchor.ProviderSHA256
	root, err := filepath.EvalSymlinks(filepath.Dir(f.config.pinFile))
	if err != nil {
		t.Fatal(err)
	}
	signerFile := filepath.Join(root, "recovery-signer")
	if err := os.WriteFile(signerFile, bytes.Repeat([]byte{7}, 32), 0600); err != nil {
		t.Fatal(err)
	}
	sealFile := f.env["BARRIER_SEAL_FILE"]
	f.env["PHOTO_RECOVERY_ENABLED"] = "true"
	f.env["DATABASE_NAME"] = "p4u_media_restore_photo_approved_fixture"
	f.env["RECOVERY_DATABASE_LOGIN_ROLE"] = "photo_recovery_fixture"
	f.env["RECOVERY_ASSET_ID"] = anchor.Scope.AssetID
	f.env["RECOVERY_LEASE_ID"] = uuid.NewString()
	f.env["RECOVERY_CHANGE_ID"] = candidate.ApprovalChangeID
	f.env["RECOVERY_INVENTORY_SHA256"] = inventory.SHA256
	f.env["RECOVERY_DRAIN_SECONDS"] = "1"
	f.env["RECOVERY_SIGNING_SEED_FILE"] = signerFile
	f.env["BARRIER_SEAL_FILE"] = ""
	f.env["RECOVERY_ROLE_ARN"] = "arn:aws:iam::123456789012:role/photo-recovery"
	f.env["RECOVERY_WRITERS_FENCED"] = "true"
	value := func(name string) string { return f.env[name] }
	loads, storageEffects, verifications := 0, 0, 0
	inspections, brokerStarts := 0, 0
	inventoryVersion := "synthetic-historical-version"
	complete, loseReply := false, false
	deps := approvedPhotoDependencies{claim: func(ctx context.Context, cfg originalRecoveryConfig, s *photoPinnedSource) (approvedPhotoRecoveryLease, func(), error) {
		if s.pin != request.Pin || cfg.change != candidate.ApprovalChangeID {
			return nil, nil, errRestoreBlocked
		}
		return lease, func() {}, nil
	}, loadAWS: func(ctx context.Context, b media.DeliveryPhotoStorageBinding) (aws.Config, error) {
		if !lease.held || b != f.binding {
			t.Fatal("provider initialized outside exact held owner scope")
		}
		loads++
		return aws.Config{Region: b.Region}, ctx.Err()
	}, broker: func(ctx context.Context, _ aws.Config, cfg media.S3PhotoBundleRecoveryConfig, _ string, _ []byte, authority media.PhotoBundleRecoveryAuthority) (approvedPhotoStorage, error) {
		brokerStarts++
		if !lease.held || !cfg.RecoveryWritersFenced {
			t.Fatal("broker initialized without held current authority")
		}
		return approvedPhotoStorageFunc(func(ctx context.Context, r media.PhotoBundleRecoveryRequest) (string, error) {
			err := authority.WithExclusivePhotoRecovery(ctx, r, func(ctx context.Context, a media.PhotoBundleRecoveryAuthorization) error {
				if a.OriginalPending != prior || a.Pending.Pending != candidate || a.Asset != lease.asset || a.CheckExclusive(ctx) != nil {
					return errRestoreBlocked
				}
				if !complete {
					storageEffects++
					complete = true
				}
				return nil
			})
			if loseReply {
				return "", errRestoreBlocked
			}
			return strings.Repeat("f", 64), err
		}), nil
	}, verifier: func(context.Context, aws.Config, media.S3PhotoBundleRecoveryConfig, string, []byte) (mediaerasurejournal.PhotoRecoveryProviderObserver, error) {
		return approvedPhotoObserverFunc(func(ctx context.Context, p mediaerasurejournal.PendingReceipt) (mediaerasurejournal.Verified, error) {
			if !lease.held || !complete || p.Pending != candidate {
				return mediaerasurejournal.Verified{}, errRestoreBlocked
			}
			verifications++
			return mediaerasurejournal.Verified{Lookup: p.Pending.Lookup(), PendingSHA256: p.SHA256, ObservedAt: time.Now().UTC(), ProofSHA256: strings.Repeat("f", 64)}, nil
		}), nil
	}, inventoryReader: func(context.Context, aws.Config, media.S3PhotoBundleRecoveryConfig, string, []byte) (approvedPhotoInventoryReader, error) {
		return approvedPhotoInventoryFunc(func(ctx context.Context, r media.PhotoBundleRecoveryRequest, authority media.PhotoBundleRecoveryAuthority) (media.PhotoRecoveryInventory, error) {
			err := authority.WithExclusivePhotoRecovery(ctx, r, func(ctx context.Context, a media.PhotoBundleRecoveryAuthorization) error {
				if !lease.held || a.OriginalPending != prior || a.Pending.Pending != candidate || a.CheckExclusive(ctx) != nil {
					return errRestoreBlocked
				}
				inspections++
				return nil
			})
			return media.PhotoRecoveryInventory{
				CutoffAt: candidate.CutoffAt,
				Original: media.PhotoRecoveryObjectInventory{CurrentVersionID: anchor.ProviderVersionID, Versions: []media.PhotoRecoveryVersion{
					{VersionID: inventoryVersion, LastModified: candidate.CutoffAt},
				}},
				Processed: media.PhotoRecoveryObjectInventory{CurrentVersionID: anchor.PhotoBundle.DerivedVersionID},
			}, err
		}), nil
	}}
	runPhase := func(phase string, want int) originalRecoveryResult {
		t.Helper()
		var out, diag bytes.Buffer
		code := runApprovedPhotoRecovery(t.Context(), phase, value, &out, &diag, deps)
		if code != want {
			t.Fatalf("%s returned %d want %d: %s", phase, code, want, diag.String())
		}
		if want != 3 {
			if out.Len() != 0 {
				t.Fatal("blocked phase emitted success")
			}
			return originalRecoveryResult{}
		}
		var result originalRecoveryResult
		if json.Unmarshal(out.Bytes(), &result) != nil {
			t.Fatal("invalid aggregate output")
		}
		for _, secret := range []string{anchor.Scope.SubjectID, anchor.Scope.AssetID, anchor.ProviderVersionID, anchor.PhotoBundle.DerivedVersionID, root, inventoryVersion} {
			if strings.Contains(out.String()+diag.String(), secret) {
				t.Fatal("private owner/provider locator exposed")
			}
		}
		return result
	}
	prepared := runPhase("prepare-photo-recovery", 3)
	if prepared.Status != "PENDING_PROTECTED" || prepared.Checkpoint == nil || loads != 0 {
		t.Fatal("prepare initialized provider or lost checkpoint")
	}
	if repeated := runPhase("prepare-photo-recovery", 3); repeated.Checkpoint == nil || *repeated.Checkpoint != *prepared.Checkpoint {
		t.Fatal("lost preparation reply changed successor")
	}
	f.env["RECOVERY_PENDING_CHECKPOINT_SHA256"] = prepared.Checkpoint.SHA256
	f.env["RECOVERY_SIGNING_SEED_FILE"] = ""
	f.env["PROVIDER_FENCE_SCOPE_FILE"] = filepath.Join(root, "photo-scope.json")
	runPhase("describe-photo-recovery", 3)
	if loads != 0 {
		t.Fatal("offline scope description initialized cloud credentials")
	}
	var scope mediawriterfence.PhotoScope
	body, err := os.ReadFile(f.env["PROVIDER_FENCE_SCOPE_FILE"])
	if err != nil || json.Unmarshal(body, &scope) != nil || !scope.Valid() || scope.ProcessorRoleARN != f.binding.ProcessorRoleARN || scope.ProcessedObjectKeySHA256 == scope.ObjectKeySHA256 {
		t.Fatal("scope omitted photo writer or second key", err)
	}
	f.env["BARRIER_SEAL_FILE"] = sealFile
	f.env["PROVIDER_FENCE_FILE"] = filepath.Join(root, "photo-fence.json")
	f.env["PROVIDER_FENCE_PUBLIC_KEY_FILE"] = filepath.Join(root, "independent-public")
	issuer := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{17}, 32))
	if err := os.WriteFile(f.env["PROVIDER_FENCE_PUBLIC_KEY_FILE"], issuer.Public().(ed25519.PublicKey), 0600); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	attestation := mediawriterfence.PhotoAttestation{Scope: scope, FenceActivatedAt: now.Add(-2 * time.Second), DrainedAt: now.Add(-time.Second), IssuedAt: now, ExpiresAt: now.Add(3 * time.Minute), PriorWritersDrained: true, ConfigurationLocked: true}
	message, err := attestation.SigningBytes()
	if err != nil {
		t.Fatal(err)
	}
	body, err = json.Marshal(mediawriterfence.PhotoEnvelope{Attestation: attestation, Signature: hex.EncodeToString(ed25519.Sign(issuer, message))})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.env["PROVIDER_FENCE_FILE"], body, 0600); err != nil {
		t.Fatal(err)
	}
	f.env["PROVIDER_VERSION_INVENTORY_FILE"] = filepath.Join(root, "version-inventory.json")
	observed := runPhase("inspect-photo-recovery", 3)
	if retry := runPhase("inspect-photo-recovery", 3); retry != observed || inspections != 2 || brokerStarts != 0 || storageEffects != 0 {
		t.Fatal("inspection was not read-only and repeatable")
	}
	privateInventory, err := os.ReadFile(f.env["PROVIDER_VERSION_INVENTORY_FILE"])
	info, statErr := os.Stat(f.env["PROVIDER_VERSION_INVENTORY_FILE"])
	digest := sha256.Sum256(privateInventory)
	if err != nil || statErr != nil || info.Mode().Perm() != 0600 || observed.Status != "VERSION_INVENTORY_WRITTEN" ||
		observed.InventorySHA256 != hex.EncodeToString(digest[:]) || !bytes.Contains(privateInventory, []byte(inventoryVersion)) {
		t.Fatal("private inventory file and public digest did not match")
	}
	inventoryVersion = "changed-historical-version"
	runPhase("inspect-photo-recovery", 1)
	current, err := os.ReadFile(f.env["PROVIDER_VERSION_INVENTORY_FILE"])
	if err != nil || !bytes.Equal(current, privateInventory) || brokerStarts != 0 {
		t.Fatal("a different observation replaced prior evidence")
	}
	f.env["PROVIDER_VERSION_INVENTORY_FILE"] = filepath.Join(f.config.journalDir, "inventory.json")
	runPhase("inspect-photo-recovery", 2)
	loseReply = true
	runPhase("erase-photo-recovery", 1)
	loseReply = false
	runPhase("erase-photo-recovery", 3)
	if storageEffects != 1 {
		t.Fatal("lost storage acknowledgement repeated its effect")
	}
	f.env["RECOVERY_SIGNING_SEED_FILE"] = signerFile
	f.env["RECOVERY_SUCCESSOR_RESTORE_ID"] = uuid.NewString()
	verified := runPhase("verify-photo-recovery", 3)
	if verified.Status != "VERIFIED_PROTECTED" || verified.Checkpoint == nil || verifications != 1 {
		t.Fatal("verification did not protect exact proof")
	}
	repeated := runPhase("verify-photo-recovery", 3)
	if repeated.Checkpoint == nil || *repeated.Checkpoint != *verified.Checkpoint || verifications != 2 {
		t.Fatal("verification retry changed successor or omitted fresh observation", repeated.Checkpoint, verified.Checkpoint, verifications)
	}
	source, err = openPhotoPinnedSource(t.Context(), f.config)
	if err != nil {
		t.Fatal(err)
	}
	defer source.close()
	pin := f.pin
	pin.RestoreID = f.env["RECOVERY_SUCCESSOR_RESTORE_ID"]
	pin.Checkpoint = *verified.Checkpoint
	if _, err := source.store.PinnedLatest(t.Context(), pin); !errors.Is(err, mediaerasurejournal.ErrCheckpointMismatch) {
		t.Fatal("verified recovery cleared completion fence", err)
	}
}
