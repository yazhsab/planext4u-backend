//go:build integration

package media_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/erasurepolicy"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

func TestPostgresBoundSignatureWorkerProtectsReceiptsBeforeStorageAndCompletion(t *testing.T) {
	const key = "BOUND_SIGNATURE_WORKER_DATABASE_TEST_URL"
	if dsn := os.Getenv(key); dsn != "" {
		target, err := url.Parse(dsn)
		if err != nil || (target.Hostname() != "127.0.0.1" && target.Hostname() != "localhost") || !strings.HasPrefix(target.Path, "/p4u_authority_") {
			t.Fatal("bound signature worker requires a disposable local authority database")
		}
	}
	f := newExpiredErasureFixture(t, key)
	f.registry.SetBoundDeliverySignatureErasureEnabled(true)
	f.live.SetBoundDeliverySignatureErasureEnabled(true)
	if err := f.registry.Ready(f.ctx); err != nil {
		t.Fatal(err)
	}
	f.policy(0, 0)
	legacy := f.closedDeliverySignature(f.subject, "IN", false)
	binding := media.SignatureOriginalBinding{GenerationID: uuid.New(), TenantID: uuid.MustParse(f.tenant), Country: "IN",
		Partition: "aws", AccountID: "123456789012", Region: "ap-south-1", Bucket: "p4u-bound-erasure-fixture", KeyPrefix: "tenants/" + f.tenant + "/owners/"}
	fingerprint, err := binding.Fingerprint()
	if err != nil {
		t.Fatal(err)
	}
	journalID, id := uuid.New(), uuid.NewString()
	journalDescriptor := strings.Repeat("d", 64)
	f.exec(`INSERT INTO media.delivery_signature_storage_namespaces(id,tenant_id,country,descriptor_sha256) VALUES($1,$2,'IN',$3)`, binding.GenerationID, f.tenant, fingerprint)
	f.exec(`INSERT INTO media.bound_delivery_signature_erasure_namespaces(namespace_id,journal_namespace_id,journal_descriptor_sha256,enabled) VALUES($1,$2,$3,true)`, binding.GenerationID, journalID, journalDescriptor)
	app := integrationfixture.RuntimePool(t, f.ctx, f.root, "planext4u_media_runtime")
	runtime := integrationfixture.RuntimePool(t, f.ctx, f.root, "planext4u_media_bound_erasure_runtime")
	var now time.Time
	if err := f.root.QueryRow(f.ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		t.Fatal(err)
	}
	created, expires := now.Add(-time.Minute), now.Add(2*time.Second)
	checksum, providerVersion := strings.Repeat("e", 64), "fixture-bound-version/10=="
	args := []any{f.tenant, "IN", f.subject, legacy.ResourceID, id, binding.GenerationID, fingerprint}
	assertBool := func(row interface{ Scan(...any) error }) {
		t.Helper()
		var value bool
		if err := row.Scan(&value); err != nil || !value {
			t.Fatal("exact original authority failed", err)
		}
	}
	assertBool(app.QueryRow(f.ctx, createSignatureOriginal, append(args, "image/png", checksum, int64(31), created, expires)...))
	f.exec(`UPDATE media.assets SET lifecycle_state='PENDING_SCAN',version=2,updated_at=clock_timestamp() WHERE id=$1`, id)
	assertBool(app.QueryRow(f.ctx, sealSignatureOriginal, append(args, providerVersion, checksum)...))
	if remaining := time.Until(expires.Add(time.Second)); remaining > 0 {
		timer := time.NewTimer(remaining + 50*time.Millisecond)
		defer timer.Stop()
		select {
		case <-f.ctx.Done():
			t.Fatal(f.ctx.Err())
		case <-timer.C:
		}
	}
	approval := f.erasePayload(1)
	approval["namespace_id"], approval["descriptor_sha256"] = binding.GenerationID.String(), journalDescriptor
	mismatch := f.propose(erasurepolicy.EraseBoundDeliverySignatures, f.subject, approval)
	if _, err := f.ops.Approve(f.approver, mismatch.ID, mismatch.Revision); !errors.Is(err, adminops.ErrErasureExecutionBlocked) {
		t.Fatalf("wrong generation descriptor reached owner approval: %v", err)
	}
	approval["descriptor_sha256"] = fingerprint
	approved := f.apply(erasurepolicy.EraseBoundDeliverySignatures, f.subject, approval)
	assertStatus := func(expected string) {
		t.Helper()
		var status string
		if err := f.admin.QueryRow(f.ctx, `SELECT media.bound_delivery_signature_erasure_status($1,'IN',$2)`, f.tenant, approved.ID).Scan(&status); err != nil || status != expected {
			t.Fatalf("bound status=%q want=%q error=%v", status, expected, err)
		}
	}
	assertStatus("QUEUED")
	var oldClaim *string
	if err := app.QueryRow(f.ctx, `SELECT media.claim_unused_delivery_signature_erasure($1,1)::text`, uuid.New()).Scan(&oldClaim); err != nil || oldClaim != nil {
		t.Fatal("older worker saw the bound job", err)
	}
	path := t.TempDir()
	if err := os.Chmod(path, 0o700); err != nil {
		t.Fatal(err)
	}
	seal := bytes.Repeat([]byte{0x97}, 32)
	if err := mediaerasurejournal.ProvisionDirectory(f.ctx, path, journalID.String(), seal); err != nil {
		t.Fatal(err)
	}
	journal, err := mediaerasurejournal.OpenDirectory(f.ctx, path, journalID.String(), seal)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = journal.Close() })
	checkpointPath := t.TempDir()
	if err := os.Chmod(checkpointPath, 0o700); err != nil {
		t.Fatal(err)
	}
	publicKey, signingKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	const inventoryLimit = 32
	if err := mediaerasurejournal.ProvisionCheckpointStore(f.ctx, checkpointPath, journalDescriptor, journal, inventoryLimit, signingKey); err != nil {
		t.Fatal(err)
	}
	checkpointStore, err := mediaerasurejournal.OpenCheckpointStore(f.ctx, checkpointPath, journalID.String(), journalDescriptor, publicKey)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = checkpointStore.Close() })
	authority, err := mediaerasurejournal.NewProtectionAuthority(journal, checkpointStore, inventoryLimit, signingKey)
	if err != nil {
		t.Fatal(err)
	}
	requestKey := make([]byte, 32)
	if _, err := rand.Read(requestKey); err != nil {
		t.Fatal(err)
	}
	handler, err := mediaerasurejournal.NewProtectionHandler(authority, requestKey)
	if err != nil {
		t.Fatal(err)
	}
	// A short private path fits the Unix socket address limit on macOS and Linux.
	socketDir, err := os.MkdirTemp("/tmp", "p4u-bound-checkpoint-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(socketDir) })
	socketPath := filepath.Join(socketDir, "authority.sock")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	if err := os.Chmod(socketPath, 0o600); err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: time.Second}
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	t.Cleanup(func() {
		_ = server.Close()
		if err := <-serverDone; err != nil && !errors.Is(err, http.ErrServerClosed) {
			t.Error(err)
		}
	})
	client, err := mediaerasurejournal.NewProtectionClient(socketPath, requestKey, publicKey)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.CloseIdleConnections)
	lookup := mediaerasurejournal.Lookup{Scope: mediaerasurejournal.Scope{TenantID: f.tenant, Country: "IN", SubjectID: f.subject, AssetID: id,
		NamespaceID: binding.GenerationID.String()}, ApprovalChangeID: approved.ID}
	var protectPending, protectVerified, calls int
	var pendingDigest string
	permitPending, permitVerified := false, false
	checkpoint := boundCheckpointFixture(func(ctx context.Context, gotJournal, descriptor string, gotLookup mediaerasurejournal.Lookup, pending, verified string) error {
		status, err := journal.Read(ctx, gotLookup)
		if err != nil || gotLookup != lookup || gotJournal != journalID.String() || descriptor != journalDescriptor || status.Pending.SHA256 != pending ||
			status.Pending.Pending.Anchor.ProviderVersionID != providerVersion || status.Pending.Pending.Anchor.ProviderSHA256 != checksum {
			t.Fatal("protection authority did not receive the exact retained scope", err)
		}
		if pendingDigest == "" {
			pendingDigest = pending
		} else if pendingDigest != pending {
			t.Fatal("a retry changed the durable PENDING receipt")
		}
		if !permitPending {
			return mediaerasurejournal.ErrUnavailable
		}
		if verified != "" {
			if !permitVerified {
				return mediaerasurejournal.ErrUnavailable
			}
			if status.Verified == nil || status.Verified.SHA256 != verified {
				t.Fatal("checkpoint did not receive the exact VERIFIED receipt")
			}
			protectVerified++
		} else {
			protectPending++
		}
		return client.ProtectReceipt(ctx, gotJournal, descriptor, gotLookup, pending, verified)
	})
	provider := boundPurgeFixture(func(_ context.Context, asset media.Asset, gotLookup mediaerasurejournal.Lookup, gotPending string, cutoff time.Time) (string, error) {
		calls++
		if !permitPending || protectPending == 0 || gotPending != pendingDigest || gotLookup != lookup || asset.ID != id || asset.SHA256 != checksum ||
			asset.ResourceID != legacy.ResourceID || asset.State != media.StateDeleted || asset.Version != 4 || cutoff.Before(expires) {
			t.Fatal("provider ran before independent protection or outside the exact approved scope")
		}
		if calls == 1 {
			return "", media.ErrDependency
		}
		return strings.Repeat("f", 64), nil
	})
	worker, err := media.NewBoundSignatureErasureWorker(runtime, binding, journalID, journalDescriptor, journal, checkpoint, provider, time.Second)
	if err != nil || worker.Ready(f.ctx) != nil {
		t.Fatal("bound worker not ready", err)
	}
	run := func(wantStatus string, wantCalls int, failed bool) {
		t.Helper()
		f.exec(`UPDATE media.bound_delivery_signature_erasure_jobs SET next_attempt_at=clock_timestamp() WHERE asset_id=$1`, id)
		claimed, err := worker.RunOnce(f.ctx)
		if !claimed || (failed && !errors.Is(err, media.ErrDependency)) || (!failed && err != nil) || calls != wantCalls {
			t.Fatalf("worker claim=%v calls=%d want=%d err=%v", claimed, calls, wantCalls, err)
		}
		assertStatus(wantStatus)
	}
	run("RETRY", 0, true)
	permitPending = true
	run("RETRY", 1, true)
	run("RETRY", 2, true)
	status, err := journal.Read(f.ctx, lookup)
	if err != nil || status.Verified == nil || protectVerified != 0 {
		t.Fatal("provider result did not survive loss before verified checkpoint", err)
	}
	latest, ref, err := checkpointStore.Latest(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := journal.Reconcile(f.ctx, inventoryLimit, latest, ref, publicKey); !errors.Is(err, mediaerasurejournal.ErrCheckpointMismatch) {
		t.Fatalf("restore accepted a journal tail missing from the protected checkpoint: %v", err)
	}
	permitVerified = true
	run("VERIFIED", 3, false)
	latest, ref, err = checkpointStore.Latest(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	inventory, err := journal.Reconcile(f.ctx, inventoryLimit, latest, ref, publicKey)
	if err != nil || inventory.PendingCount != 1 || inventory.VerifiedCount != 1 || len(inventory.Assets) != 1 || inventory.Assets[0].Anchor.Scope != lookup.Scope {
		t.Fatal("independent checkpoint did not reconcile the exact complete inventory", err)
	}
	var gotPending, gotVerified string
	if err := f.root.QueryRow(f.ctx, `SELECT pending_journal_receipt_sha256,verified_journal_receipt_sha256 FROM media.bound_delivery_signature_erasure_jobs WHERE asset_id=$1`, id).
		Scan(&gotPending, &gotVerified); err != nil || gotPending != status.Pending.SHA256 || gotVerified != status.Verified.SHA256 || protectVerified < 1 {
		t.Fatal("database completion did not match both durable protected receipts", err)
	}
	if claimed, err := worker.RunOnce(f.ctx); claimed || err != nil || calls != 3 {
		t.Fatalf("completed job claimed again: %v", err)
	}
}

type boundCheckpointFixture func(context.Context, string, string, mediaerasurejournal.Lookup, string, string) error

func (f boundCheckpointFixture) ProtectReceipt(ctx context.Context, journal, descriptor string, lookup mediaerasurejournal.Lookup, pending, verified string) error {
	return f(ctx, journal, descriptor, lookup, pending, verified)
}

type boundPurgeFixture func(context.Context, media.Asset, mediaerasurejournal.Lookup, string, time.Time) (string, error)

func (f boundPurgeFixture) PurgeSignatureOriginal(ctx context.Context, asset media.Asset, lookup mediaerasurejournal.Lookup, pending string, cutoff time.Time) (string, error) {
	return f(ctx, asset, lookup, pending, cutoff)
}
