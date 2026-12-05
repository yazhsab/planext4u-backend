//go:build linux || darwin

package mediaerasurejournal

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type recoveryGuard func(context.Context, RestorePin, string, func(context.Context) error) error

func (guard recoveryGuard) WithRecoveryQuarantine(ctx context.Context, pin RestorePin, inventorySHA string, apply func(context.Context) error) error {
	return guard(ctx, pin, inventorySHA, apply)
}

func (recoveryGuard) CheckRecoveryPin(ctx context.Context, _ RestorePin) error { return ctx.Err() }

type recoveryObserver func(context.Context, PendingReceipt) (Verified, error)

func (observer recoveryObserver) VerifyPendingSignatureOriginalRestore(ctx context.Context, pending PendingReceipt) (Verified, error) {
	return observer(ctx, pending)
}

type recoveryFixture struct {
	journal     *Directory
	store       *CheckpointStore
	authority   *ProtectionAuthority
	signer      ed25519.PrivateKey
	request     VerifiedRecoveryRequest
	pending     PendingReceipt
	predecessor SignedCheckpoint
}

func setupRecovery(t *testing.T) recoveryFixture {
	t.Helper()
	_, _, journal := provisioned(t)
	authority, store, signer := fixtureAuthority(t, journal)
	p := fixturePending()
	pending := mustPending(t, journal, p)
	protectFixture(t, authority, pending, "")
	head, ref := mustLatest(t, store)
	scope := p.Anchor.Scope
	pin := RestorePin{
		RestoreID: "99f236ce-470e-47ac-ac52-70ed9cb60058", JournalID: journalID, JournalSHA256: fixtureJournalDescriptor, Checkpoint: ref,
		Scope: RestoreScope{TenantID: scope.TenantID, Country: scope.Country, NamespaceID: scope.NamespaceID, NamespaceSHA256: p.Anchor.NamespaceSHA256},
	}
	return recoveryFixture{
		journal: journal, store: store, authority: authority, signer: signer,
		request: VerifiedRecoveryRequest{Pin: pin, Lookup: p.Lookup(), PendingSHA256: pending.SHA256}, pending: pending, predecessor: head,
	}
}

func (f recoveryFixture) guard(t *testing.T) recoveryGuard {
	t.Helper()
	return func(ctx context.Context, pin RestorePin, inventorySHA string, apply func(context.Context) error) error {
		if pin != f.request.Pin || inventorySHA != f.predecessor.Checkpoint.InventorySHA256 {
			t.Fatal("operator did not check exact independent predecessor and quarantine")
		}
		return apply(ctx)
	}
}

func (f recoveryFixture) observer(t *testing.T, observed time.Time) recoveryObserver {
	t.Helper()
	return func(_ context.Context, pending PendingReceipt) (Verified, error) {
		if pending != f.pending {
			t.Fatal("read-only provider verification used another pending receipt")
		}
		return Verified{Lookup: pending.Pending.Lookup(), PendingSHA256: pending.SHA256, ProofSHA256: strings.Repeat("f", 64), ObservedAt: observed}, nil
	}
}

func TestRecoverVerifiedDurableIntentRestartAndLostAcknowledgement(t *testing.T) {
	f := setupRecovery(t)
	ctx := t.Context()
	originalTime := f.pending.Pending.AuthorizedAt.Add(time.Second)
	candidate := Verified{
		Lookup: f.request.Lookup, PendingSHA256: f.request.PendingSHA256,
		ProofSHA256: strings.Repeat("f", 64), ObservedAt: originalTime,
	}
	body, err := json.Marshal(candidate)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate process interruption after the signed independent intent
	// reached disk and before the journal VERIFIED append.
	if err := f.store.locked(ctx, true, func(context.Context) error {
		return f.store.writeRecoveryIntent(f.request, f.predecessor, candidate, digest(body), f.signer)
	}); err != nil {
		t.Fatal(err)
	}
	if status, err := f.journal.Read(ctx, f.request.Lookup); err != nil || status.Verified != nil {
		t.Fatal("test did not start from durable intent with pending journal")
	}

	reopened, err := OpenCheckpointStore(ctx, f.store.path, journalID, fixtureJournalDescriptor, f.signer.Public().(ed25519.PublicKey))
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	restarted, err := NewProtectionAuthority(f.journal, reopened, fixtureInventoryBound, f.signer)
	if err != nil {
		t.Fatal(err)
	}
	lost := errors.New("synthetic operator acknowledgement lost")
	guard := recoveryGuard(func(ctx context.Context, pin RestorePin, inventorySHA string, apply func(context.Context) error) error {
		if err := f.guard(t)(ctx, pin, inventorySHA, apply); err != nil {
			return err
		}
		return lost
	})
	if ref, err := restarted.RecoverVerifiedReceipt(ctx, f.request, guard, f.observer(t, originalTime.Add(time.Second))); !errors.Is(err, lost) || ref != (CheckpointRef{}) {
		t.Fatalf("test did not lose acknowledgement of accepted CAS: %v", err)
	}
	head, durable := mustLatest(t, reopened)
	if durable.Generation != f.request.Pin.Checkpoint.Generation+1 || head.Checkpoint.PreviousSHA256 != f.request.Pin.Checkpoint.SHA256 ||
		!exactVerificationDelta(f.predecessor.Checkpoint.Commitments, head.Checkpoint.Commitments, receiptName(f.request.Lookup, "verified"), digest(body)) {
		t.Fatal("independent protected head did not preserve only the exact VERIFIED delta")
	}
	if status, err := f.journal.Read(ctx, f.request.Lookup); err != nil || status.Verified == nil ||
		status.Verified.Verified.ObservedAt != originalTime || status.Verified.SHA256 != digest(body) {
		t.Fatalf("restart changed persisted verification identity: %v", err)
	}

	retry, err := restarted.RecoverVerifiedReceipt(ctx, f.request, f.guard(t), f.observer(t, originalTime.Add(2*time.Second)))
	if err != nil || retry != durable {
		t.Fatalf("lost acknowledgement did not replay exact successor: %v", err)
	}
	if f.request.Pin.Checkpoint == durable {
		t.Fatal("the recovery operation rewrote the operator pin")
	}
}

func TestRecoveryProtectsOnlyExactExistingTailAfterProviderProof(t *testing.T) {
	f := setupRecovery(t)
	ctx := t.Context()
	verified, err := f.journal.AppendVerified(ctx, Verified{
		Lookup: f.request.Lookup, PendingSHA256: f.pending.SHA256, ObservedAt: f.pending.Pending.AuthorizedAt.Add(time.Second),
		ProofSHA256: strings.Repeat("f", 64),
	})
	if err != nil {
		t.Fatal(err)
	}
	wrongProof := recoveryObserver(func(context.Context, PendingReceipt) (Verified, error) {
		return Verified{Lookup: f.request.Lookup, PendingSHA256: f.pending.SHA256, ProofSHA256: strings.Repeat("a", 64), ObservedAt: verified.Verified.ObservedAt.Add(time.Second)}, nil
	})
	if _, err := f.authority.RecoverVerifiedReceipt(ctx, f.request, f.guard(t), wrongProof); !errors.Is(err, ErrConflict) {
		t.Fatalf("mismatched independent provider proof accepted: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(f.store.path, recoveryIntentName(f.request))); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("mismatched proof created a durable recovery intent")
	}
	if _, ref := mustLatest(t, f.store); ref != f.request.Pin.Checkpoint {
		t.Fatal("mismatched proof moved independently protected latest")
	}

	observer := f.observer(t, verified.Verified.ObservedAt.Add(time.Second))
	if _, err := f.authority.RecoverVerifiedReceipt(ctx, f.request, f.guard(t), observer); err != nil {
		t.Fatalf("exact existing verified tail could not recover: %v", err)
	}
	head, ref := mustLatest(t, f.store)
	if ref.Generation != f.request.Pin.Checkpoint.Generation+1 ||
		!exactVerificationDelta(f.predecessor.Checkpoint.Commitments, head.Checkpoint.Commitments, receiptName(f.request.Lookup, "verified"), verified.SHA256) {
		t.Fatal("verified tail did not publish exact successor")
	}
}

func TestRecoveryRejectsUnrelatedTailAndUnprovenQuarantine(t *testing.T) {
	t.Run("unrelated valid tail", func(t *testing.T) {
		f := setupRecovery(t)
		other := f.pending.Pending
		other.Anchor.Scope.AssetID = "00fe5c26-0137-407c-a9b5-dfe13142389f"
		mustPending(t, f.journal, other)
		observer := recoveryObserver(func(context.Context, PendingReceipt) (Verified, error) {
			t.Fatal("unrelated tail reached provider")
			return Verified{}, nil
		})
		if _, err := f.authority.RecoverVerifiedReceipt(t.Context(), f.request, f.guard(t), observer); !errors.Is(err, ErrCheckpointMismatch) {
			t.Fatalf("unrelated valid tail accepted: %v", err)
		}
		if _, ref := mustLatest(t, f.store); ref != f.request.Pin.Checkpoint {
			t.Fatal("unrelated tail moved independently protected latest")
		}
	})
	t.Run("missing quarantine", func(t *testing.T) {
		f := setupRecovery(t)
		guard := recoveryGuard(func(context.Context, RestorePin, string, func(context.Context) error) error {
			return ErrUnavailable
		})
		observer := recoveryObserver(func(context.Context, PendingReceipt) (Verified, error) {
			t.Fatal("unproven quarantine reached provider")
			return Verified{}, nil
		})
		if _, err := f.authority.RecoverVerifiedReceipt(t.Context(), f.request, guard, observer); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("unproven owner quarantine accepted: %v", err)
		}
		if _, err := os.Lstat(filepath.Join(f.store.path, recoveryIntentName(f.request))); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("unproven quarantine created durable recovery intent")
		}
	})
}

func TestRecoveryRejectsCorruptIntentAndSupersededApproval(t *testing.T) {
	t.Run("corrupt intent", func(t *testing.T) {
		f := setupRecovery(t)
		ctx := t.Context()
		candidate := Verified{
			Lookup: f.request.Lookup, PendingSHA256: f.request.PendingSHA256,
			ProofSHA256: strings.Repeat("f", 64), ObservedAt: f.pending.Pending.AuthorizedAt.Add(time.Second),
		}
		data, err := json.Marshal(candidate)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.store.locked(ctx, true, func(context.Context) error {
			return f.store.writeRecoveryIntent(f.request, f.predecessor, candidate, digest(data), f.signer)
		}); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(f.store.path, recoveryIntentName(f.request))
		sealed, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		sealed[len(sealed)-3] ^= 1
		if err := os.WriteFile(path, sealed, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := f.authority.RecoverVerifiedReceipt(ctx, f.request, f.guard(t), f.observer(t, candidate.ObservedAt)); !errors.Is(err, ErrIntegrity) {
			t.Fatalf("corrupt independent intent accepted: %v", err)
		}
		if _, ref := mustLatest(t, f.store); ref != f.request.Pin.Checkpoint {
			t.Fatal("corrupt intent altered protected latest")
		}
	})
	t.Run("superseded approval", func(t *testing.T) {
		f := setupRecovery(t)
		later := f.pending.Pending
		later.ApprovalChangeID = "change-" + strings.Repeat("a", 64)
		if later.ApprovalChangeID == f.request.Lookup.ApprovalChangeID {
			later.ApprovalChangeID = "change-" + strings.Repeat("b", 64)
		}
		later.PolicyRevision++
		pending := mustPending(t, f.journal, later)
		protectFixture(t, f.authority, pending, "")
		head, ref := mustLatest(t, f.store)
		f.predecessor, f.request.Pin.Checkpoint = head, ref
		if _, err := f.authority.RecoverVerifiedReceipt(t.Context(), f.request, f.guard(t), recoveryObserver(func(context.Context, PendingReceipt) (Verified, error) {
			t.Fatal("superseded approval reached provider")
			return Verified{}, nil
		})); !errors.Is(err, ErrConflict) {
			t.Fatalf("superseded protected pending receipt could be recovered: %v", err)
		}
	})
}

func TestRecoveryDoesNotAcceptAValidButUnrelatedSignedSuccessor(t *testing.T) {
	f := setupRecovery(t)
	ctx := t.Context()
	candidate := Verified{
		Lookup: f.request.Lookup, PendingSHA256: f.request.PendingSHA256,
		ProofSHA256: strings.Repeat("f", 64), ObservedAt: f.pending.Pending.AuthorizedAt.Add(time.Second),
	}
	data, err := json.Marshal(candidate)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.locked(ctx, true, func(context.Context) error {
		return f.store.writeRecoveryIntent(f.request, f.predecessor, candidate, digest(data), f.signer)
	}); err != nil {
		t.Fatal(err)
	}
	verified, err := f.journal.AppendVerified(ctx, candidate)
	if err != nil {
		t.Fatal(err)
	}
	other := f.pending.Pending
	other.Anchor.Scope.AssetID = "00fe5c26-0137-407c-a9b5-dfe13142389f"
	mustPending(t, f.journal, other)
	if err := f.authority.ProtectReceipt(ctx, journalID, fixtureJournalDescriptor, f.request.Lookup, f.pending.SHA256, verified.SHA256); !errors.Is(err, ErrConflict) {
		t.Fatalf("ordinary authority did not respect operator reservation: %v", err)
	}
	if err := f.authority.ProtectReceipt(ctx, journalID, fixtureJournalDescriptor, f.request.Lookup, f.pending.SHA256, ""); !errors.Is(err, ErrConflict) {
		t.Fatalf("ordinary pending acknowledgement bypassed operator reservation: %v", err)
	}
	// Simulate an independently valid but competing head already stored
	// before this operator reopened, without using the protected worker API.
	if err := f.store.locked(ctx, true, func(ctx context.Context) error {
		inventory, err := f.journal.captureForCheckpoint(ctx, fixtureInventoryBound)
		if err != nil {
			return err
		}
		signed := sealInventory(inventory, f.request.Pin.Checkpoint, f.signer, nil)
		return f.store.publish(signed, signed.ref(), f.signer)
	}); err != nil {
		t.Fatal(err)
	}
	_, unrelated := mustLatest(t, f.store)
	if unrelated.Generation != f.request.Pin.Checkpoint.Generation+1 {
		t.Fatal("fixture did not produce a valid competing signed successor")
	}
	if _, err := f.authority.RecoverVerifiedReceipt(ctx, f.request, f.guard(t), f.observer(t, candidate.ObservedAt)); !errors.Is(err, ErrCheckpointMismatch) {
		t.Fatalf("a valid but unrelated signed successor was acknowledged: %v", err)
	}
	if _, ref := mustLatest(t, f.store); ref != unrelated {
		t.Fatal("operator recovery rewrote the independent competing head")
	}
}

type mountedRecoveryGuard struct {
	recoveryGuard
	path string
}

func (guard mountedRecoveryGuard) CheckRecoveryPin(ctx context.Context, pin RestorePin) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	current, err := ReadRestorePin(guard.path)
	if err != nil || current != pin {
		return ErrCheckpointMismatch
	}
	return nil
}

func TestRecoveryRejectsPinRevokedWhileWaitingForStoreLock(t *testing.T) {
	f := setupRecovery(t)
	ctx := t.Context()
	pinFile := filepath.Join(privateFixtureDirectory(t), "independent-pin")
	writePin := func(pin RestorePin) {
		t.Helper()
		data, err := json.Marshal(pin)
		if err != nil {
			t.Fatal(err)
		}
		next := pinFile + ".new"
		if err := os.WriteFile(next, data, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(next, pinFile); err != nil {
			t.Fatal(err)
		}
	}
	writePin(f.request.Pin)
	guard := mountedRecoveryGuard{recoveryGuard: f.guard(t), path: pinFile}
	held, unlock, observationChecked := make(chan struct{}), make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(unlock) })
	defer release()
	holderResult := make(chan error, 1)
	observer := recoveryObserver(func(ctx context.Context, pending PendingReceipt) (Verified, error) {
		go func() {
			holderResult <- f.store.locked(ctx, true, func(ctx context.Context) error {
				close(held)
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-unlock:
					return nil
				}
			})
		}()
		select {
		case <-ctx.Done():
			return Verified{}, ctx.Err()
		case <-held:
		}
		if err := guard.CheckRecoveryPin(ctx, f.request.Pin); err != nil {
			return Verified{}, err
		}
		close(observationChecked)
		return Verified{
			Lookup: pending.Pending.Lookup(), PendingSHA256: pending.SHA256,
			ProofSHA256: strings.Repeat("f", 64), ObservedAt: pending.Pending.AuthorizedAt.Add(time.Second),
		}, nil
	})
	result := make(chan error, 1)
	go func() {
		_, err := f.authority.RecoverVerifiedReceipt(ctx, f.request, guard, observer)
		result <- err
	}()
	select {
	case err := <-result:
		t.Fatalf("recovery exited before the lock-wait fixture was established: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("recovery did not reach the provider observation")
	case <-observationChecked:
	}
	// The observer has confirmed the original pin while another writer
	// holds the checkpoint lock. Revoke it before recovery can enter CAS.
	revoked := f.request.Pin
	revoked.RestoreID = "88f236ce-470e-47ac-ac52-70ed9cb60058"
	writePin(revoked)
	release()
	if err := <-holderResult; err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if !errors.Is(err, ErrCheckpointMismatch) {
			t.Fatalf("revoked independent pin did not stop recovery: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("recovery did not finish after releasing the checkpoint lock")
	}
	if _, err := os.Lstat(filepath.Join(f.store.path, recoveryIntentName(f.request))); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("revoked independent pin wrote a recovery intent")
	}
	if status, err := f.journal.Read(ctx, f.request.Lookup); err != nil || status.Verified != nil {
		t.Fatalf("revoked independent pin appended a VERIFIED record: %v", err)
	}
	if _, ref := mustLatest(t, f.store); ref != f.request.Pin.Checkpoint {
		t.Fatal("revoked independent pin changed the protected checkpoint")
	}
}
