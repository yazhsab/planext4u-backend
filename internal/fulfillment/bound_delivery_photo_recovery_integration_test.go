//go:build integration && (linux || darwin)

package fulfillment_test

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

type photoRecoveryMaterial struct {
	journalPath, storePath string
	key                    []byte
	signer                 ed25519.PrivateKey
}

type photoPendingRecoveryObserver func(context.Context, mediaerasurejournal.PendingReceipt) (mediaerasurejournal.Verified, error)

func (o photoPendingRecoveryObserver) VerifyPendingPhotoBundleRestore(ctx context.Context, p mediaerasurejournal.PendingReceipt) (mediaerasurejournal.Verified, error) {
	return o(ctx, p)
}

type photoRecoveryLostReply struct {
	mediaerasurejournal.PhotoRecoveryQuarantineGuard
}

func (g photoRecoveryLostReply) WithPhotoRecoveryQuarantine(ctx context.Context, pin mediaerasurejournal.RestorePin, inventory string, apply func(context.Context) error) error {
	if err := g.PhotoRecoveryQuarantineGuard.WithPhotoRecoveryQuarantine(ctx, pin, inventory, apply); err != nil {
		return err
	}
	return media.ErrDependency
}

// Fork only this synthetic fixture's exact current journal/checkpoint so its
// recovery cannot alter the parent worker's independent retry acceptance.
func copyPhotoRecoveryFixture(t *testing.T, source string) string {
	t.Helper()
	target := t.TempDir()
	if err := os.Chmod(target, 0700); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(source)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
			t.Fatal("unexpected synthetic recovery fixture entry", err)
		}
		raw, err := os.ReadFile(filepath.Join(source, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(target, entry.Name()), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	return target
}

func qualifyReadOnlyPhotoRecovery(t *testing.T, ctx context.Context, root *pgxpool.Pool, dump []byte,
	binding media.DeliveryPhotoStorageBinding, material photoRecoveryMaterial, asset string) {
	t.Helper()
	restored := restorePhotoBackup(t, ctx, root, dump)
	owner := integrationfixture.RuntimePool(t, ctx, restored, "planext4u_media_owner")
	otherOwner := integrationfixture.RuntimePool(t, ctx, restored, "planext4u_media_owner")
	runtime := integrationfixture.RuntimePool(t, ctx, restored, "planext4u_media_runtime")
	journalPath, storePath := copyPhotoRecoveryFixture(t, material.journalPath), copyPhotoRecoveryFixture(t, material.storePath)
	var journalID string
	if err := restored.QueryRow(ctx, `SELECT journal_namespace_id::text FROM media.bound_delivery_photo_erasure_namespaces WHERE namespace_id=$1`, binding.GenerationID).Scan(&journalID); err != nil {
		t.Fatal(err)
	}
	journal, err := mediaerasurejournal.OpenDeliveryPhotoDirectory(ctx, journalPath, journalID, material.key)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	key := material.signer.Public().(ed25519.PublicKey)
	store, err := mediaerasurejournal.OpenCheckpointStore(ctx, storePath, journalID, strings.Repeat("d", 64), key)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	head, ref, err := store.Latest(ctx)
	if err != nil || head.Checkpoint.PendingCount != 1 || head.Checkpoint.VerifiedCount != 0 {
		t.Fatal("fixture must begin with protected PENDING", err)
	}
	inventory, err := journal.Reconcile(ctx, 64, head, ref, key)
	if err != nil || len(inventory.Assets) != 1 {
		t.Fatal(err)
	}
	pending := inventory.Assets[0].Approvals[0].Pending
	fingerprint, _ := binding.Fingerprint()
	pin := mediaerasurejournal.RestorePin{RestoreID: uuid.NewString(), Scope: mediaerasurejournal.RestoreScope{TenantID: binding.TenantID.String(), Country: "IN", NamespaceID: binding.GenerationID.String(), NamespaceSHA256: fingerprint}, JournalID: journalID, JournalSHA256: strings.Repeat("d", 64), Checkpoint: ref}
	pinFile := filepath.Join(t.TempDir(), "independent-pin")
	writePin := func(pin mediaerasurejournal.RestorePin) {
		t.Helper()
		raw, err := json.Marshal(pin)
		if err != nil || os.WriteFile(pinFile, raw, 0600) != nil {
			t.Fatal("independent fixture pin unavailable", err)
		}
	}
	writePin(pin)
	checkForPin := func(expected mediaerasurejournal.RestorePin) func(context.Context) error {
		return func(context.Context) error {
			current, err := mediaerasurejournal.ReadRestorePin(pinFile)
			if err != nil || current != expected {
				return media.ErrDependency
			}
			return nil
		}
	}
	checkPin := checkForPin(pin)
	plan, err := media.LoadBoundPhotoRestorePlan(ctx, pin, journal, store, key, 64)
	if err != nil {
		t.Fatal(err)
	}
	restorer, err := media.NewBoundPhotoRestorer(otherOwner, plan)
	if err != nil {
		t.Fatal(err)
	}
	guard, err := media.NewBoundPhotoRecoveryQuarantine(owner, pin, pending, checkPin)
	if err != nil {
		t.Fatal(err)
	}
	authority, err := mediaerasurejournal.NewProtectionAuthority(journal, store, 64, material.signer)
	if err != nil {
		t.Fatal(err)
	}
	request := mediaerasurejournal.PhotoVerifiedRecoveryRequest{Pin: pin, Lookup: pending.Pending.Lookup(), PendingSHA256: pending.SHA256}
	calls := 0
	observer := photoPendingRecoveryObserver(func(ctx context.Context, p mediaerasurejournal.PendingReceipt) (mediaerasurejournal.Verified, error) {
		calls++
		if p != pending || p.Pending.Anchor.PhotoBundle.DerivedVersionID != "derived-bound-photo-version" {
			t.Fatal("recovery observer received another two-object plan")
		}
		if state, err := restorer.Finish(ctx); err != nil || state != "BLOCKED" {
			t.Fatal("owner quarantine was not held throughout provider observation", state, err)
		}
		var now time.Time
		if err := restored.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
			t.Fatal(err)
		}
		return mediaerasurejournal.Verified{Lookup: p.Pending.Lookup(), PendingSHA256: p.SHA256, ObservedAt: now, ProofSHA256: strings.Repeat("e", 64)}, nil
	})
	t.Run("missing durable quarantine blocks before provider", func(t *testing.T) {
		if _, err := authority.RecoverPhotoVerifiedReceipt(ctx, request, guard, observer); err == nil || calls != 0 {
			t.Fatal("missing owner incident reached provider", err, calls)
		}
	})
	result, err := restorer.Reconcile(ctx, nil, checkPin)
	if err != nil || result.Status != "QUARANTINED" || result.LocalTombstones != 1 {
		t.Fatal("actual archive tombstone replay failed", result, err)
	}
	t.Run("wrong role and inventory cannot observe storage", func(t *testing.T) {
		wrong, err := media.NewBoundPhotoRecoveryQuarantine(runtime, pin, pending, checkPin)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := authority.RecoverPhotoVerifiedReceipt(ctx, request, wrong, observer); err == nil || calls != 0 {
			t.Fatal("ordinary Media role acquired restore recovery", err)
		}
		if err := guard.WithPhotoRecoveryQuarantine(ctx, pin, strings.Repeat("a", 64), func(context.Context) error { t.Fatal("wrong inventory authorized"); return nil }); err == nil {
			t.Fatal("wrong independently pinned inventory admitted")
		}
	})
	t.Run("pin revocation during observation prevents publication", func(t *testing.T) {
		revoked := pin
		revoked.RestoreID = uuid.NewString()
		observe := photoPendingRecoveryObserver(func(ctx context.Context, p mediaerasurejournal.PendingReceipt) (mediaerasurejournal.Verified, error) {
			proof, err := observer(ctx, p)
			writePin(revoked)
			return proof, err
		})
		_, err := authority.RecoverPhotoVerifiedReceipt(ctx, request, guard, observe)
		writePin(pin)
		if err == nil {
			t.Fatal("revoked incident published a verified successor")
		}
		if _, got, err := store.Latest(ctx); err != nil || got != ref {
			t.Fatal("revoked pin changed the independent head", err)
		}
	})
	t.Run("lost database fence prevents publication", func(t *testing.T) {
		var pid int
		if err := owner.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
			t.Fatal(err)
		}
		observe := photoPendingRecoveryObserver(func(ctx context.Context, p mediaerasurejournal.PendingReceipt) (mediaerasurejournal.Verified, error) {
			proof, err := observer(ctx, p)
			var terminated bool
			if e := restored.QueryRow(ctx, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE pid=$1 AND datname=current_database()`, pid).Scan(&terminated); e != nil || !terminated {
				t.Fatal("owned fixture transaction termination failed", e)
			}
			return proof, err
		})
		if _, err := authority.RecoverPhotoVerifiedReceipt(ctx, request, guard, observe); err == nil {
			t.Fatal("dropped database fence published a verified successor")
		}
		if _, got, err := store.Latest(ctx); err != nil || got != ref {
			t.Fatal("lost database fence changed the independent head", err)
		}
	})
	t.Run("lost operator reply recovers exact successor after restart", func(t *testing.T) {
		if _, err := authority.RecoverPhotoVerifiedReceipt(ctx, request, photoRecoveryLostReply{guard}, observer); err == nil {
			t.Fatal("lost operator acknowledgement was reported as success")
		}
		_, successor, err := store.Latest(ctx)
		if err != nil || successor.Generation != ref.Generation+1 {
			t.Fatal("verification successor was not durably protected", err)
		}
		status, err := journal.Read(ctx, pending.Pending.Lookup())
		if err != nil || status.Verified == nil {
			t.Fatal("verified journal receipt missing", err)
		}
		verified := *status.Verified
		restarted, err := mediaerasurejournal.NewProtectionAuthority(journal, store, 64, material.signer)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := restarted.RecoverPhotoVerifiedReceipt(ctx, request, guard, observer); err != nil || got != successor {
			t.Fatal("retry did not return exact retained successor", got, err)
		}
		status, err = journal.Read(ctx, pending.Pending.Lookup())
		if err != nil || status.Verified == nil || *status.Verified != verified {
			t.Fatal("retry changed the durable proof or timestamp", err)
		}
		if state, err := restorer.Finish(ctx); err != nil || state != "QUARANTINED" {
			t.Fatal("journal recovery automatically released owner serving", state, err)
		}
		if _, err := media.LoadBoundPhotoRestorePlan(ctx, pin, journal, store, key, 64); err == nil {
			t.Fatal("old independent pin adopted its own recovery successor")
		}
		pin.RestoreID, pin.Checkpoint = uuid.NewString(), successor
		writePin(pin)
		plan, err := media.LoadBoundPhotoRestorePlan(ctx, pin, journal, store, key, 64)
		if err != nil {
			t.Fatal(err)
		}
		next, err := media.NewBoundPhotoRestorer(otherOwner, plan)
		if err != nil {
			t.Fatal(err)
		}
		fresh := photoRestoreObserver{verify: func(ctx context.Context, s mediaerasurejournal.Status) (string, time.Time, error) {
			if s.Verified == nil || *s.Verified != verified {
				t.Fatal("new incident did not retain recovered verification")
			}
			var now time.Time
			if err := restored.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
				t.Fatal(err)
			}
			return strings.Repeat("f", 64), now, nil
		}}
		if result, err := next.Reconcile(ctx, fresh, checkForPin(pin)); err != nil || result.Status != "RELEASED" || result.ProviderReconciled != 1 {
			t.Fatal("independent successor adoption and fresh provider proof did not release", result, err)
		}
		if err := guard.WithPhotoRecoveryQuarantine(ctx, request.Pin, inventory.SHA256, func(context.Context) error { t.Fatal("old incident resumed"); return nil }); !errors.Is(err, media.ErrDependency) {
			t.Fatal("superseded recovery incident was not rejected", err)
		}
	})
}
