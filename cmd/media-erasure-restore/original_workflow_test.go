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

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
	"github.com/yazhsab/planext4u-backend/internal/mediawriterfence"
)

type originalSequenceLease struct {
	request          mediaerasurejournal.PendingRecoveryRequest
	denied           bool
	checks           int
	pendingChecks    int
	denyPendingAfter int
	onCheck          func()
}

func (l *originalSequenceLease) PendingRequest(context.Context) (mediaerasurejournal.PendingRecoveryRequest, error) {
	return l.request, nil
}
func (l *originalSequenceLease) WithPendingRecoveryDatabaseAuthorization(ctx context.Context, r mediaerasurejournal.PendingRecoveryRequest, _ string, apply func(context.Context, func(context.Context) error) error) error {
	if r != l.request {
		return errRestoreBlocked
	}
	return apply(ctx, func(ctx context.Context) error {
		l.pendingChecks++
		if l.denyPendingAfter > 0 && l.pendingChecks >= l.denyPendingAfter {
			return errRestoreBlocked
		}
		return ctx.Err()
	})
}
func (l *originalSequenceLease) WithProviderRecoveryDatabaseAuthorization(ctx context.Context, r media.SignatureOriginalRecoveryRequest, ref mediaerasurejournal.CheckpointRef, resolve media.ReadSignatureRestoreRecoveryProtectedPending, apply func(context.Context, media.SignatureRestoreRecoveryDatabaseAuthorization) error) error {
	prior, fresh, err := resolve(ctx, l.request, ref)
	if err != nil {
		return err
	}
	if r.RestoreID != l.request.Pin.RestoreID || r.OriginalPendingSHA256 != prior.SHA256 || r.PendingSHA256 != fresh.SHA256 {
		return errRestoreBlocked
	}
	return apply(ctx, media.SignatureRestoreRecoveryDatabaseAuthorization{Pin: l.request.Pin, OriginalPending: prior, Pending: fresh,
		Cutoff: fresh.Pending.CutoffAt, AttemptSHA256: strings.Repeat("9", 64), LeaseUntil: time.Now().UTC().Add(time.Minute),
		CheckDatabaseAuthority: func(context.Context) error {
			l.checks++
			if l.onCheck != nil {
				l.onCheck()
			}
			if l.denied {
				return errRestoreBlocked
			}
			return nil
		},
	})
}

func TestOriginalRecoveryOperatorSequencePreservesExactAuthority(t *testing.T) {
	ctx := t.Context()
	f := fixtureSource(t, true)
	// A failed guard regression may not reach an external endpoint.
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "no-config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "no-credentials"))
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_ACCESS_KEY_ID", "synthetic-only")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "synthetic-only")
	t.Setenv("AWS_ENDPOINT_URL_STS", "http://127.0.0.1:0")
	t.Setenv("AWS_ENDPOINT_URL_S3", "http://127.0.0.1:0")
	pin := f.pin
	binding := media.SignatureOriginalBinding{TenantID: uuid.MustParse(pin.Scope.TenantID), GenerationID: uuid.MustParse(pin.Scope.NamespaceID), Country: pin.Scope.Country,
		Partition: "aws", Region: "ap-south-1", AccountID: "123456789012", Bucket: "p4u-synthetic-restore", KeyPrefix: "tenants/" + pin.Scope.TenantID + "/owners/"}
	bindingSHA, err := binding.Fingerprint()
	if err != nil {
		t.Fatal(err)
	}
	pin.Scope.NamespaceSHA256 = bindingSHA
	provider := &awsRestoreProof{namespace: media.S3SignatureOriginalConfig{Binding: binding, UploadRoleARN: "arn:aws:iam::123456789012:role/upload",
		WorkerRoleARN: "arn:aws:iam::123456789012:role/worker", RecoveryRoleARN: "arn:aws:iam::123456789012:role/recovery", RecoveryWritersFenced: true}, seal: bytes.Repeat([]byte{5}, 32)}
	original := fixturePending()
	original.Anchor.NamespaceSHA256 = bindingSHA
	prior := appendStatus(t, f.source.journal, original, false).Pending
	seed := bytes.Repeat([]byte{7}, 32)
	signer := ed25519.NewKeyFromSeed(seed)
	authority, err := mediaerasurejournal.NewProtectionAuthority(f.source.journal, f.source.store, f.config.maxFiles, signer)
	if err != nil {
		t.Fatal(err)
	}
	if err := authority.ProtectReceipt(ctx, pin.JournalID, pin.JournalSHA256, prior.Pending.Lookup(), prior.SHA256, ""); err != nil {
		t.Fatal(err)
	}
	signed, ref, err := f.source.store.Latest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pin.Checkpoint = ref
	f.source.pin = pin
	writeFixturePin(t, f.config.pinFile, pin)
	fresh := original
	fresh.PolicyRevision++
	fresh.ApprovalChangeID = "change-" + strings.Repeat("f", 64)
	fresh.AuthorizedAt = fresh.AuthorizedAt.Add(time.Hour)
	request := mediaerasurejournal.PendingRecoveryRequest{Pin: pin, PriorLookup: original.Lookup(), PriorPendingSHA256: prior.SHA256, ReservationSHA256: strings.Repeat("8", 64), Candidate: fresh}
	lease := &originalSequenceLease{request: request}
	op, err := openOriginalOperation(ctx, f.source, lease)
	if err != nil {
		t.Fatal(err)
	}
	// The first DB check passes. The second check is inside the journal's
	// exclusive store lock. Lost authority must leave both records unchanged.
	lease.denyPendingAfter = 2
	if _, err := op.prepare(ctx, signer); !errors.Is(err, errRestoreBlocked) {
		t.Fatal("disconnected DB authority entered the PENDING CAS", err)
	}
	if _, latest, err := f.source.store.Latest(ctx); err != nil || latest != ref {
		t.Fatal("denied authority advanced the signed head", err)
	}
	if _, err := f.source.journal.Read(ctx, fresh.Lookup()); !errors.Is(err, mediaerasurejournal.ErrNotFound) {
		t.Fatal("denied authority appended fresh PENDING", err)
	}
	lease.denyPendingAfter = 0
	successor, err := op.prepare(ctx, signer)
	if err != nil {
		t.Fatal(err)
	}
	if replay, err := op.prepare(ctx, signer); err != nil || replay != successor {
		t.Fatalf("exact PENDING replay changed the protected successor: %v", err)
	}
	root, err := filepath.EvalSymlinks(filepath.Dir(f.config.pinFile))
	if err != nil {
		t.Fatal(err)
	}
	config := originalRecoveryConfig{source: f.config, asset: uuid.MustParse(fresh.Anchor.Scope.AssetID), change: fresh.ApprovalChangeID,
		pendingHead: successor.SHA256, inventory: signed.Checkpoint.InventorySHA256, drain: 90 * time.Second,
		scopeFile: filepath.Join(root, "scope"), fenceFile: filepath.Join(root, "fence"), fenceKeyFile: filepath.Join(root, "fence-key")}
	if err := op.describeFence(ctx, config, provider, successor); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(config.scopeFile)
	if err != nil {
		t.Fatal(err)
	}
	var scope mediawriterfence.Scope
	if err := json.Unmarshal(body, &scope); err != nil {
		t.Fatal(err)
	}
	exact, _ := json.Marshal(scope)
	policy, _ := media.SignatureOriginalRecoveryPolicyFingerprint(provider.namespace)
	keyHash := sha256.Sum256([]byte(binding.KeyPrefix + fresh.Anchor.Scope.SubjectID + "/media/" + fresh.Anchor.Scope.AssetID))
	anchorSHA, _ := mediaerasurejournal.AnchorDigest(fresh.Anchor)
	_, current, err := op.resolve(ctx, request, successor)
	if err != nil {
		t.Fatal(err)
	}
	want := mediawriterfence.Scope{TenantID: pin.Scope.TenantID, Country: pin.Scope.Country, NamespaceID: pin.Scope.NamespaceID, ProviderBindingSHA256: bindingSHA, BucketPolicySHA256: policy,
		UploadRoleARN: provider.namespace.UploadRoleARN, WorkerRoleARN: provider.namespace.WorkerRoleARN, RecoveryRoleARN: provider.namespace.RecoveryRoleARN,
		RestoreID: pin.RestoreID, SourceCheckpointSHA256: pin.Checkpoint.SHA256, SourceInventorySHA256: config.inventory, PendingCheckpointSHA256: successor.SHA256,
		ReservationSHA256: request.ReservationSHA256, AnchorSHA256: anchorSHA, ObjectKeySHA256: hex.EncodeToString(keyHash[:]), OriginalPendingSHA256: prior.SHA256, PendingSHA256: current.SHA256, DrainSeconds: 90}
	info, err := os.Stat(config.scopeFile)
	if err != nil || scope != want || !bytes.Equal(body, exact) || info.Mode().Perm() != 0o600 || lease.checks < 3 {
		t.Fatal("scope is not exact private canonical owner-authorized output", err)
	}
	if err := op.describeFence(ctx, config, provider, successor); err != nil {
		t.Fatal("exact descriptor replay failed", err)
	}
	if err := os.WriteFile(config.scopeFile, []byte("different"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := op.describeFence(ctx, config, provider, successor); !errors.Is(err, errRestoreBlocked) {
		t.Fatal("conflicting output was not rejected", err)
	}
	unchanged, _ := os.ReadFile(config.scopeFile)
	if string(unchanged) != "different" {
		t.Fatal("conflicting output overwritten")
	}
	other := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{17}, 32))
	if err := os.WriteFile(config.fenceKeyFile, other.Public().(ed25519.PublicKey), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	attestation := mediawriterfence.Attestation{Scope: scope, FenceActivatedAt: now.Add(-3 * time.Minute), DrainedAt: now.Add(-time.Minute), IssuedAt: now.Add(-time.Second), ExpiresAt: now.Add(time.Minute), PriorWritersDrained: true, ConfigurationLocked: true}
	writeProof := func(path string, proof mediawriterfence.Attestation) {
		t.Helper()
		message, err := proof.SigningBytes()
		if err != nil {
			t.Fatal(err)
		}
		body, err := json.Marshal(mediawriterfence.Envelope{Attestation: proof, Signature: hex.EncodeToString(ed25519.Sign(other, message))})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	wrong := attestation
	wrong.Scope.ObjectKeySHA256 = strings.Repeat("6", 64)
	writeProof(config.fenceFile, wrong)
	if err := op.eraseOriginal(ctx, config, provider, successor); !errors.Is(err, mediawriterfence.ErrUnauthorized) {
		t.Fatalf("untrusted object scope reached storage: %v", err)
	}
	writeProof(config.fenceFile, attestation)
	lease.denied = true
	if err := op.eraseOriginal(ctx, config, provider, successor); !errors.Is(err, errRestoreBlocked) {
		t.Fatalf("revoked database authority reached storage: %v", err)
	}
	lease.denied = false
	replaceAt := lease.checks + 2
	lease.onCheck = func() {
		if lease.checks == replaceAt {
			writeProof(config.fenceFile+".replacement", attestation)
			if err := os.Rename(config.fenceFile+".replacement", config.fenceFile); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := op.eraseOriginal(ctx, config, provider, successor); !errors.Is(err, mediawriterfence.ErrReplaced) {
		t.Fatalf("replaced fence proof reached storage: %v", err)
	}
	lease.onCheck = nil

	const successorIncident = "2b45a64b-9c62-469b-91a3-78fb0dc6efd0"
	observations := 0
	observer := fakePendingProvider(func(_ context.Context, got mediaerasurejournal.PendingReceipt) (mediaerasurejournal.Verified, error) {
		if got != current {
			t.Fatal("read-only observation selected the wrong PENDING receipt")
		}
		observations++
		return mediaerasurejournal.Verified{Lookup: got.Pending.Lookup(), PendingSHA256: got.SHA256,
			ObservedAt: got.Pending.AuthorizedAt.Add(time.Duration(observations) * time.Second), ProofSHA256: strings.Repeat("c", 64)}, nil
	})
	final, err := op.verify(ctx, signer, successor, successorIncident, observer)
	if err != nil || final.Generation != successor.Generation+1 {
		t.Fatalf("synthetic read-only observation did not protect exact VERIFIED successor: %v", err)
	}
	if retry, err := op.verify(ctx, signer, successor, successorIncident, observer); err != nil || retry != final || observations != 2 {
		t.Fatalf("VERIFIED replay did not return the same signed reference: %v", err)
	}
	if originalPin, err := mediaerasurejournal.ReadRestorePin(f.config.pinFile); err != nil || originalPin != pin {
		t.Fatalf("operator sequence moved the independently mounted source pin: %v", err)
	}
	stagedPin := pin
	stagedPin.RestoreID, stagedPin.Checkpoint = successorIncident, final
	if _, err := f.source.store.PinnedRestoreLatest(ctx, stagedPin); err != nil {
		t.Fatalf("staged successor could not be opened for owner reconciliation: %v", err)
	}
	if _, err := f.source.store.PinnedLatest(ctx, stagedPin); !errors.Is(err, mediaerasurejournal.ErrCheckpointMismatch) {
		t.Fatalf("completion fence did not block ordinary startup: %v", err)
	}
}
