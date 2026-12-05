//go:build linux || darwin

package mediaerasurejournal

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type pendingRecoveryFixture struct {
	recoveryFixture
	pendingRequest PendingRecoveryRequest
}

type pendingRecoveryGuardFixture struct {
	f     *pendingRecoveryFixture
	check func(context.Context, RestorePin) error
	with  func(context.Context, func(context.Context) error) error
	t     *testing.T
}

func (g pendingRecoveryGuardFixture) CheckRecoveryPin(ctx context.Context, pin RestorePin) error {
	if pin != g.f.pendingRequest.Pin {
		g.t.Fatal("authority checked a different independently mounted pin")
	}
	if g.check != nil {
		return g.check(ctx, pin)
	}
	return ctx.Err()
}

func (g pendingRecoveryGuardFixture) WithPendingRecoveryAuthorization(ctx context.Context, request PendingRecoveryRequest,
	inventorySHA256 string, apply func(context.Context) error) error {
	if request != g.f.pendingRequest || inventorySHA256 != g.f.predecessor.Checkpoint.InventorySHA256 {
		return ErrConflict
	}
	if g.with != nil {
		return g.with(ctx, apply)
	}
	return apply(ctx)
}

func setupPendingRecovery(t *testing.T) *pendingRecoveryFixture {
	t.Helper()
	base := setupRecovery(t)
	candidate := base.pending.Pending
	candidate.ApprovalChangeID = "change-" + strings.Repeat("7", 64)
	candidate.PolicyRevision++
	candidate.AuthorizedAt = candidate.AuthorizedAt.Add(time.Second)
	candidate.EvidenceID = "39f236ce-470e-47ac-ac52-70ed9cb60058"
	return &pendingRecoveryFixture{recoveryFixture: base, pendingRequest: PendingRecoveryRequest{
		Pin: base.request.Pin, PriorLookup: base.request.Lookup, PriorPendingSHA256: base.pending.SHA256,
		ReservationSHA256: strings.Repeat("9", 64), Candidate: candidate,
	}}
}

func (f *pendingRecoveryFixture) guardPending(t *testing.T) pendingRecoveryGuardFixture {
	t.Helper()
	return pendingRecoveryGuardFixture{f: f, t: t}
}

func (f *pendingRecoveryFixture) assertOriginalHead(t *testing.T) {
	t.Helper()
	if _, head := mustLatest(t, f.store); head != f.pendingRequest.Pin.Checkpoint {
		t.Fatal("unaccepted recovery changed protected checkpoint")
	}
	if pending, err := f.journal.Read(t.Context(), f.pendingRequest.PriorLookup); err != nil || pending.Pending != f.pending || pending.Verified != nil {
		t.Fatalf("recovery changed original PENDING receipt: %v", err)
	}
}

func hasRecoveryLink(t *testing.T, root *os.Root, name string) bool {
	t.Helper()
	_, err := root.Lstat(name)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return err == nil
}

func TestPendingRecoveryCrashStagesAndLostAcknowledgement(t *testing.T) {
	for _, stage := range []string{"signed intent", "approval index", "complete journal tail"} {
		t.Run(stage, func(t *testing.T) {
			f := setupPendingRecovery(t)
			ctx := t.Context()
			request := f.pendingRequest
			delta := pendingDelta(request.Candidate)
			original := request.Pin.Checkpoint
			failure := errors.New("synthetic stop after durable stage")
			state, err := f.authority.loadPendingRecovery(ctx, request)
			if err != nil {
				t.Fatal(err)
			}
			next := state.successor.ref()
			guard := f.guardPending(t)
			guard.check = func(ctx context.Context, _ RestorePin) error {
				want, root := recoveryIntentIndex(original), f.store.root
				if stage == "approval index" {
					want, root = delta.approval.Index, f.journal.root
				}
				if stage == "complete journal tail" {
					want, root = delta.pending.Index, f.journal.root
				}
				if hasRecoveryLink(t, root, want) {
					return failure
				}
				return ctx.Err()
			}
			if ref, err := f.authority.RecoverPendingReceipt(ctx, request, guard); !errors.Is(err, failure) || ref != (CheckpointRef{}) {
				t.Fatalf("crash fixture did not stop at exact durable boundary: %v", err)
			}
			f.assertOriginalHead(t)
			approval := hasRecoveryLink(t, f.journal.root, delta.approval.Index)
			pending := hasRecoveryLink(t, f.journal.root, delta.pending.Index)
			if approval != (stage != "signed intent") || pending != (stage == "complete journal tail") {
				t.Fatal("journal links did not match stopped stage")
			}
			if approval && !pending {
				if _, err := f.journal.Capture(ctx, fixtureInventoryBound); !errors.Is(err, ErrIncomplete) {
					t.Fatalf("public capture accepted dangling partial record: %v", err)
				}
			}
			if err := f.authority.ProtectReceipt(ctx, journalID, fixtureJournalDescriptor, f.request.Lookup, f.pending.SHA256, ""); !errors.Is(err, ErrConflict) {
				t.Fatalf("generic acknowledgement bypassed signed predecessor reservation: %v", err)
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
			lost := errors.New("synthetic lost acknowledgement")
			guard = f.guardPending(t)
			guard.with = func(ctx context.Context, apply func(context.Context) error) error {
				if err := apply(ctx); err != nil {
					return err
				}
				return lost
			}
			if ref, err := restarted.RecoverPendingReceipt(ctx, request, guard); !errors.Is(err, lost) || ref != (CheckpointRef{}) {
				t.Fatalf("lost acknowledgement did not follow exact CAS: %v", err)
			}
			head, durable := mustLatest(t, reopened)
			if durable != next || head.Checkpoint.PreviousSHA256 != original.SHA256 ||
				!preservesCommitments(f.predecessor.Checkpoint.Commitments, head.Checkpoint.Commitments) ||
				len(head.Checkpoint.Commitments) != len(f.predecessor.Checkpoint.Commitments)+2 ||
				commitmentDigest(head.Checkpoint.Commitments, delta.approval.Index) != delta.approval.SHA256 ||
				commitmentDigest(head.Checkpoint.Commitments, delta.pending.Index) != delta.pending.SHA256 {
				t.Fatal("protected head did not publish exactly the approved two commitments")
			}
			persisted, err := f.journal.Read(ctx, request.Candidate.Lookup())
			if err != nil || persisted.Pending != (PendingReceipt{Pending: request.Candidate, SHA256: delta.pending.SHA256}) || persisted.Verified != nil {
				t.Fatalf("unexpected retained recovery PENDING receipt: %v", err)
			}
			if ref, err := restarted.RecoverPendingReceipt(ctx, request, f.guardPending(t)); err != nil || ref != durable {
				t.Fatalf("lost acknowledgement did not replay exact signed successor: %v", err)
			}
			if err := restarted.ProtectReceipt(ctx, journalID, fixtureJournalDescriptor, request.Candidate.Lookup(), delta.pending.SHA256, ""); !errors.Is(err, ErrConflict) {
				t.Fatalf("ordinary signer acknowledged the reserved successor: %v", err)
			}
			if _, err := reopened.PinnedLatest(ctx, request.Pin); !errors.Is(err, ErrCheckpointMismatch) {
				t.Fatalf("recover operation moved external pin or accepted stale pin: %v", err)
			}
			repinned := request.Pin
			repinned.Checkpoint = durable
			if _, err := reopened.PinnedLatest(ctx, repinned); !errors.Is(err, ErrCheckpointMismatch) {
				t.Fatalf("ordinary restore accepted a newly reserved PENDING head: %v", err)
			}
			legacy := VerifiedRecoveryRequest{Pin: repinned, Lookup: request.Candidate.Lookup(), PendingSHA256: delta.pending.SHA256}
			if _, err := restarted.RecoverVerifiedReceipt(ctx, legacy, recoveryGuard(func(context.Context, RestorePin, string, func(context.Context) error) error {
				t.Fatal("legacy verification bypassed reserved successor")
				return nil
			}), recoveryObserver(func(context.Context, PendingReceipt) (Verified, error) {
				t.Fatal("legacy observer bypassed reserved successor")
				return Verified{}, nil
			})); !errors.Is(err, ErrConflict) {
				t.Fatalf("generic VERIFIED path could consume new reserved checkpoint: %v", err)
			}
		})
	}
}

func TestPendingRecoveryRejectsChangesAndUnrelatedTails(t *testing.T) {
	for label, modify := range map[string]func(*testing.T, *pendingRecoveryFixture){
		"wrong prior digest": func(_ *testing.T, f *pendingRecoveryFixture) {
			f.pendingRequest.PriorPendingSHA256 = strings.Repeat("d", 64)
		},
		"wrong anchor": func(_ *testing.T, f *pendingRecoveryFixture) {
			f.pendingRequest.Candidate.Anchor.ProviderVersionID = "changed-original"
		},
		"wrong owner": func(_ *testing.T, f *pendingRecoveryFixture) {
			f.pendingRequest.Candidate.Anchor.Scope.SubjectID = "89f236ce-470e-47ac-ac52-70ed9cb60058"
		},
		"same approval": func(_ *testing.T, f *pendingRecoveryFixture) {
			f.pendingRequest.Candidate.ApprovalChangeID = f.pending.Pending.ApprovalChangeID
		},
		"same revision": func(_ *testing.T, f *pendingRecoveryFixture) {
			f.pendingRequest.Candidate.PolicyRevision = f.pending.Pending.PolicyRevision
		},
		"older revision": func(_ *testing.T, f *pendingRecoveryFixture) {
			f.pendingRequest.Candidate.PolicyRevision = f.pending.Pending.PolicyRevision - 1
		},
		"not freshly authorized": func(_ *testing.T, f *pendingRecoveryFixture) {
			f.pendingRequest.Candidate.AuthorizedAt = f.pending.Pending.AuthorizedAt
		},
		"unrelated valid tail": func(t *testing.T, f *pendingRecoveryFixture) {
			other := f.pending.Pending
			other.Anchor.Scope.AssetID = "00fe5c26-0137-407c-a9b5-dfe13142389f"
			mustPending(t, f.journal, other)
		},
		"exact candidate written outside signed intent": func(t *testing.T, f *pendingRecoveryFixture) {
			mustPending(t, f.journal, f.pendingRequest.Candidate)
		},
		"one dangling unrelated approval": func(t *testing.T, f *pendingRecoveryFixture) {
			if err := f.journal.put(approvalName(f.pending.Pending.Anchor.Scope.AssetID, 999), f.pendingRequest.Candidate.ApprovalChangeID); err != nil {
				t.Fatal(err)
			}
		},
		"missing predecessor record": func(t *testing.T, f *pendingRecoveryFixture) {
			if err := f.journal.root.Remove(receiptName(f.request.Lookup, "pending")); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(label, func(t *testing.T) {
			f := setupPendingRecovery(t)
			modify(t, f)
			before, err := f.journal.inventoryNames(fixtureInventoryBound)
			if err != nil {
				t.Fatal(err)
			}
			if ref, err := f.authority.RecoverPendingReceipt(t.Context(), f.pendingRequest, f.guardPending(t)); err == nil || ref != (CheckpointRef{}) {
				t.Fatal("wrong or unrelated evidence advanced protected head")
			}
			after, err := f.journal.inventoryNames(fixtureInventoryBound)
			if err != nil || !slices.Equal(before, after) ||
				hasRecoveryLink(t, f.store.root, recoveryIntentIndex(f.pendingRequest.Pin.Checkpoint)) {
				t.Fatalf("denied request mutated recovery or journal records: %v", err)
			}
			if _, head := mustLatest(t, f.store); head != f.pendingRequest.Pin.Checkpoint {
				t.Fatal("denied request changed trusted head")
			}
		})
	}
}

func TestPendingRecoveryRejectsReservationAndEvidenceSwap(t *testing.T) {
	for _, label := range []string{"other reservation", "other evidence", "new cutoff"} {
		t.Run(label, func(t *testing.T) {
			f := setupPendingRecovery(t)
			ctx := t.Context()
			state, err := f.authority.loadPendingRecovery(ctx, f.pendingRequest)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.store.locked(ctx, true, func(context.Context) error {
				return f.store.writePendingRecoveryIntent(f.pendingRequest, state.predecessor, state.successor.ref(), f.signer)
			}); err != nil {
				t.Fatal(err)
			}
			request := f.pendingRequest
			switch label {
			case "other reservation":
				request.ReservationSHA256 = strings.Repeat("5", 64)
			case "other evidence":
				request.Candidate.EvidenceID = "19f236ce-470e-47ac-ac52-70ed9cb60058"
			case "new cutoff":
				request.Candidate.CutoffAt = request.Candidate.CutoffAt.Add(time.Second)
			}
			if _, err := f.authority.RecoverPendingReceipt(ctx, request, f.guardPending(t)); !errors.Is(err, ErrConflict) {
				t.Fatalf("other owner reservation or immutable evidence replaced durable intent: %v", err)
			}
			f.assertOriginalHead(t)
			if _, err := f.journal.Read(ctx, request.Candidate.Lookup()); !errors.Is(err, ErrNotFound) {
				t.Fatalf("replacement wrote a pending receipt: %v", err)
			}
		})
	}
}

func TestPendingRecoveryRejectsPinRevokedWhileWaitingForStore(t *testing.T) {
	f := setupPendingRecovery(t)
	ctx := t.Context()
	path := filepath.Join(privateFixtureDirectory(t), "independent-pin")
	writePin := func(pin RestorePin) {
		t.Helper()
		data, err := json.Marshal(pin)
		if err != nil {
			t.Fatal(err)
		}
		staged := path + ".new"
		if err := os.WriteFile(staged, data, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(staged, path); err != nil {
			t.Fatal(err)
		}
	}
	writePin(f.pendingRequest.Pin)
	guard := f.guardPending(t)
	mounted := mountedRecoveryGuard{path: path}
	guard.check = mounted.CheckRecoveryPin
	locked, proceed := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(proceed) })
	defer release()
	lockResult := make(chan error, 1)
	guard.with = func(ctx context.Context, apply func(context.Context) error) error {
		go func() {
			lockResult <- f.store.locked(ctx, true, func(ctx context.Context) error {
				close(locked)
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-proceed:
					return nil
				}
			})
		}()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-locked:
			return apply(ctx)
		}
	}
	result := make(chan error, 1)
	go func() {
		_, err := f.authority.RecoverPendingReceipt(ctx, f.pendingRequest, guard)
		result <- err
	}()
	select {
	case err := <-result:
		t.Fatalf("CAS exited before lock fixture: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("CAS did not reach contention fixture")
	case <-locked:
	}
	revoked := f.pendingRequest.Pin
	revoked.RestoreID = "88f236ce-470e-47ac-ac52-70ed9cb60058"
	writePin(revoked)
	release()
	if err := <-lockResult; err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if !errors.Is(err, ErrCheckpointMismatch) {
			t.Fatalf("revoked pin did not stop exact CAS: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("CAS did not finish")
	}
	delta := pendingDelta(f.pendingRequest.Candidate)
	if hasRecoveryLink(t, f.store.root, recoveryIntentIndex(f.pendingRequest.Pin.Checkpoint)) ||
		hasRecoveryLink(t, f.journal.root, delta.approval.Index) || hasRecoveryLink(t, f.journal.root, delta.pending.Index) {
		t.Fatal("revoked pin created a new intent or receipt link")
	}
	f.assertOriginalHead(t)
}

func TestPendingRecoveryReadOnlyResolverAuthenticatesExactHead(t *testing.T) {
	f := setupPendingRecovery(t)
	ctx := t.Context()
	request := f.pendingRequest
	guard := f.guardPending(t)
	prospective, err := f.authority.loadPendingRecovery(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	ref := prospective.successor.ref()
	reader, err := OpenCheckpointStore(ctx, f.store.path, journalID, fixtureJournalDescriptor, f.signer.Public().(ed25519.PublicKey))
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if _, _, err := reader.ReadProtectedPendingRecovery(ctx, f.journal, fixtureInventoryBound, request, ref, guard.CheckRecoveryPin); !errors.Is(err, ErrCheckpointMismatch) {
		t.Fatalf("read-only resolver authenticated unprotected prospective successor: %v", err)
	}
	committed, err := f.authority.RecoverPendingReceipt(ctx, request, guard)
	if err != nil || committed != ref {
		t.Fatalf("exact CAS failed: %v", err)
	}
	prior, current, err := reader.ReadProtectedPendingRecovery(ctx, f.journal, fixtureInventoryBound, request, ref, guard.CheckRecoveryPin)
	if err != nil || prior != f.pending || current.Pending != request.Candidate || current.SHA256 != pendingDelta(request.Candidate).pending.SHA256 {
		t.Fatalf("read-only authority did not authenticate exact original and new receipts: %v", err)
	}
	revoked := guard
	revoked.check = func(context.Context, RestorePin) error { return ErrCheckpointMismatch }
	if _, _, err := reader.ReadProtectedPendingRecovery(ctx, f.journal, fixtureInventoryBound, request, ref, revoked.CheckRecoveryPin); !errors.Is(err, ErrCheckpointMismatch) {
		t.Fatalf("read-only resolver accepted revoked external pin: %v", err)
	}
	other := f.pending.Pending
	other.Anchor.Scope.AssetID = "00fe5c26-0137-407c-a9b5-dfe13142389f"
	mustPending(t, f.journal, other)
	if _, _, err := reader.ReadProtectedPendingRecovery(ctx, f.journal, fixtureInventoryBound, request, ref, guard.CheckRecoveryPin); !errors.Is(err, ErrCheckpointMismatch) {
		t.Fatalf("read-only resolver authenticated unrelated tail: %v", err)
	}
}

func TestPendingRecoveryHeadSealRejectsOmittedReservation(t *testing.T) {
	f := setupPendingRecovery(t)
	ctx := t.Context()
	request := f.pendingRequest
	guard := f.guardPending(t)
	ref, err := f.authority.RecoverPendingReceipt(ctx, request, guard)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(f.store.path, storeHeadName)
	signed, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var head protectedHead
	if err := json.Unmarshal(signed, &head); err != nil || head.PendingRecoveryReservationSHA != pendingRecoveryRequestSHA(request) {
		t.Fatalf("head lacks exact authenticated reservation: %v", err)
	}

	// Even if the source intent disappears independently, generic signing
	// cannot acknowledge the recovery PENDING head.
	if err := f.store.root.Remove(recoveryIntentIndex(request.Pin.Checkpoint)); err != nil {
		t.Fatal(err)
	}
	if err := f.authority.ProtectReceipt(ctx, journalID, fixtureJournalDescriptor, request.Candidate.Lookup(), pendingDelta(request.Candidate).pending.SHA256, ""); !errors.Is(err, ErrConflict) {
		t.Fatalf("missing intent bypassed authenticated reservation: %v", err)
	}
	if _, _, err := f.store.ReadProtectedPendingRecovery(ctx, f.journal, fixtureInventoryBound, request, ref, guard.CheckRecoveryPin); !errors.Is(err, ErrCheckpointMismatch) {
		t.Fatalf("read-only resolver accepted missing independently signed source intent: %v", err)
	}

	head.PendingRecoveryReservationSHA = ""
	omitted, err := json.Marshal(head)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, omitted, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.store.Latest(ctx); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("signed head accepted an omitted reservation: %v", err)
	}
}

func TestPendingRecoveryRequiresOwnerAndLatestUnverifiedPrior(t *testing.T) {
	t.Run("unproven exact owner reservation", func(t *testing.T) {
		f := setupPendingRecovery(t)
		guard := f.guardPending(t)
		guard.with = func(context.Context, func(context.Context) error) error { return ErrUnavailable }
		if _, err := f.authority.RecoverPendingReceipt(t.Context(), f.pendingRequest, guard); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("unproven owner authorization accepted: %v", err)
		}
		if hasRecoveryLink(t, f.store.root, recoveryIntentIndex(f.pendingRequest.Pin.Checkpoint)) {
			t.Fatal("unproven owner authorization wrote durable intent")
		}
		f.assertOriginalHead(t)
	})
	t.Run("prior was already verified", func(t *testing.T) {
		f := setupPendingRecovery(t)
		ctx := t.Context()
		verified, err := f.journal.AppendVerified(ctx, Verified{
			Lookup: f.request.Lookup, PendingSHA256: f.pending.SHA256,
			ObservedAt: f.pending.Pending.AuthorizedAt.Add(time.Second), ProofSHA256: strings.Repeat("f", 64),
		})
		if err != nil {
			t.Fatal(err)
		}
		protectFixture(t, f.authority, f.pending, verified.SHA256)
		head, ref := mustLatest(t, f.store)
		f.predecessor, f.pendingRequest.Pin.Checkpoint = head, ref
		if _, err := f.authority.RecoverPendingReceipt(ctx, f.pendingRequest, f.guardPending(t)); !errors.Is(err, ErrConflict) {
			t.Fatalf("already VERIFIED prior authorized physical recovery: %v", err)
		}
	})
	t.Run("prior is superseded by protected newer approval", func(t *testing.T) {
		f := setupPendingRecovery(t)
		ctx := t.Context()
		later := f.pendingRequest.Candidate
		later.ApprovalChangeID = "change-" + strings.Repeat("6", 64)
		protectFixture(t, f.authority, mustPending(t, f.journal, later), "")
		head, ref := mustLatest(t, f.store)
		f.predecessor, f.pendingRequest.Pin.Checkpoint = head, ref
		f.pendingRequest.Candidate.PolicyRevision++
		f.pendingRequest.Candidate.AuthorizedAt = later.AuthorizedAt.Add(time.Second)
		if _, err := f.authority.RecoverPendingReceipt(ctx, f.pendingRequest, f.guardPending(t)); !errors.Is(err, ErrConflict) {
			t.Fatalf("superseded PENDING prior authorized physical recovery: %v", err)
		}
	})
}
