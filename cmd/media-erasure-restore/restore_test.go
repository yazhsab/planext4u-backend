//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

const (
	journalIDFixture = "45f236ce-470e-47ac-ac52-70ed9cb60058"
	restoreIDFixture = "99f236ce-470e-47ac-ac52-70ed9cb60058"
)

type sourceFixture struct {
	config restoreConfig
	pin    restorePin
	source *pinnedSource
}

func fixtureSource(t *testing.T, empty bool) sourceFixture {
	t.Helper()
	root := t.TempDir()
	journalDir, checkpointDir := filepath.Join(root, "journal"), filepath.Join(root, "checkpoint")
	for _, directory := range []string{journalDir, checkpointDir} {
		if err := os.Mkdir(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	config := restoreConfig{
		journalDir: journalDir, storeDir: checkpointDir, pinFile: filepath.Join(root, "trusted-pin"),
		journalKeyFile: filepath.Join(root, "journal-key"), verifierFile: filepath.Join(root, "signer-public"), maxFiles: 128,
	}
	journalKey := bytes.Repeat([]byte{9}, 32)
	signer := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{7}, 32))
	verifier := signer.Public().(ed25519.PublicKey)
	for path, data := range map[string][]byte{config.journalKeyFile: journalKey, config.verifierFile: verifier} {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	if err := mediaerasurejournal.ProvisionDirectory(ctx, journalDir, journalIDFixture, journalKey); err != nil {
		t.Fatal(err)
	}
	journal, err := mediaerasurejournal.OpenDirectory(ctx, journalDir, journalIDFixture, journalKey)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	pending := fixturePending()
	scope := mediaerasurejournal.RestoreScope{TenantID: pending.Anchor.Scope.TenantID, Country: pending.Anchor.Scope.Country,
		NamespaceID: pending.Anchor.Scope.NamespaceID, NamespaceSHA256: pending.Anchor.NamespaceSHA256}
	descriptor := strings.Repeat("d", 64)
	if err := mediaerasurejournal.ProvisionCheckpointStore(ctx, checkpointDir, descriptor, journal, config.maxFiles, signer); err != nil {
		t.Fatal(err)
	}
	store, err := mediaerasurejournal.OpenCheckpointStore(ctx, checkpointDir, journalIDFixture, descriptor, verifier)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if !empty {
		protector, err := mediaerasurejournal.NewProtectionAuthority(journal, store, config.maxFiles, signer)
		if err != nil {
			t.Fatal(err)
		}
		appendStatus(t, journal, pending, true)
		later := pending
		later.PolicyRevision++
		later.ApprovalChangeID = "change-" + strings.Repeat("f", 64)
		appendStatus(t, journal, later, false)
		sameNamespace := pending
		sameNamespace.Anchor.Scope.AssetID = "80fe5c26-0137-407c-a9b5-dfe13142389f"
		last := appendStatus(t, journal, sameNamespace, true)
		neighbor := pending
		neighbor.Anchor.Scope.AssetID = "90fe5c26-0137-407c-a9b5-dfe13142389f"
		neighbor.Anchor.Scope.NamespaceID = "80fe5c26-0137-407c-a9b5-dfe13142389f"
		appendStatus(t, journal, neighbor, true)
		if err := protector.ProtectReceipt(ctx, journalIDFixture, descriptor, last.Pending.Pending.Lookup(), last.Pending.SHA256, last.Verified.SHA256); err != nil {
			t.Fatal(err)
		}
	}
	_, ref, err := store.Latest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pin := restorePin{RestoreID: restoreIDFixture, Scope: scope, JournalID: journalIDFixture, JournalSHA256: descriptor, Checkpoint: ref}
	writeFixturePin(t, config.pinFile, pin)
	source, err := openPinnedSource(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(source.close)
	return sourceFixture{config: config, pin: pin, source: source}
}

func fixturePending() mediaerasurejournal.Pending {
	observed := time.Date(2026, 3, 12, 10, 30, 0, 0, time.UTC)
	change := "change-" + strings.Repeat("a", 64)
	return mediaerasurejournal.Pending{
		Anchor: mediaerasurejournal.Anchor{
			Scope: mediaerasurejournal.Scope{
				TenantID: "26507830-d34f-4a0c-91f3-2ccbd25c377d", Country: "IN",
				SubjectID: "e73b8e84-429c-41e2-9ffd-4d71e6ddd93c", AssetID: "b8fe5c26-0137-407c-a9b5-dfe13142389f",
				NamespaceID: "e7ae58d9-cb5d-4397-95f4-a53d922ae62e",
			},
			Cohort: mediaerasurejournal.CohortUnusedDeliverySignature, ResourceID: "cc067921-04ca-4918-a7ac-5e74d62d98cf",
			OriginalChangeID: change, RetainedRevision: 3, TombstoneRevision: 4, NamespaceSHA256: strings.Repeat("b", 64),
			ProviderVersionID: "synthetic-version", ProviderSHA256: strings.Repeat("c", 64),
			LastRetainedAt: observed.Add(-48 * time.Hour), UploadExpiresAt: observed.Add(-72 * time.Hour),
		},
		ApprovalChangeID: change, PolicyRevision: 1, EvidenceID: "47ae4168-2e4e-4c00-a148-6017c16a757c",
		CatalogSHA256: strings.Repeat("d", 64), AuthorizedAt: observed, CutoffAt: observed.Add(-24 * time.Hour),
	}
}

func appendStatus(t *testing.T, journal *mediaerasurejournal.Directory, p mediaerasurejournal.Pending, verified bool) mediaerasurejournal.Status {
	t.Helper()
	receipt, err := journal.AppendPending(t.Context(), p)
	if err != nil {
		t.Fatal(err)
	}
	status := mediaerasurejournal.Status{Pending: receipt}
	if verified {
		v, err := journal.AppendVerified(t.Context(), mediaerasurejournal.Verified{
			Lookup: p.Lookup(), PendingSHA256: receipt.SHA256, ObservedAt: p.AuthorizedAt.Add(time.Second), ProofSHA256: strings.Repeat("f", 64),
		})
		if err != nil {
			t.Fatal(err)
		}
		status.Verified = &v
	}
	return status
}

func writeFixturePin(t *testing.T, path string, pin restorePin) {
	t.Helper()
	data, err := json.Marshal(pin)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPinnedPreviewValidatesWholeJournalAndProjectsLatestExactScope(t *testing.T) {
	fixture := fixtureSource(t, false)
	plan, err := fixture.source.plan(t.Context())
	if err != nil || len(plan.entries) != 2 || plan.pending != 1 {
		t.Fatalf("incorrect verified projection: %v", err)
	}
	p := fixturePending()
	var items []map[string]json.RawMessage
	if err := json.Unmarshal(plan.manifest, &items); err != nil || len(items) != 2 || len(items[0]) != 19 || len(items[1]) != 19 {
		t.Fatal("owner manifest has drifted from exact ABI")
	}
	later := plan.entries[1]
	if later.item.AssetID != p.Anchor.Scope.AssetID || later.item.PolicyRevision != 2 ||
		later.status.Verified != nil || later.item.VerifiedSHA256 != nil || string(items[1]["verified_sha256"]) != "null" {
		t.Fatal("earlier verified attempt incorrectly promoted a latest pending attempt")
	}

	env := map[string]string{
		"PIN_FILE": fixture.config.pinFile, "JOURNAL_DIR": fixture.config.journalDir, "CHECKPOINT_DIR": fixture.config.storeDir,
		"JOURNAL_KEY_FILE": fixture.config.journalKeyFile, "CHECKPOINT_PUBLIC_KEY_FILE": fixture.config.verifierFile,
	}
	getenv := func(name string) string { return env[strings.TrimPrefix(name, prefix)] }
	var output, diagnostics bytes.Buffer
	if code := run(t.Context(), []string{"preview"}, getenv, &output, &diagnostics, nil); code != 0 || diagnostics.Len() != 0 {
		t.Fatalf("preview failed: %d %s", code, diagnostics.String())
	}
	var result restoreResult
	if err := json.Unmarshal(output.Bytes(), &result); err != nil || result.Status != previewed ||
		result.Assets != 2 || result.Pending != 1 || result.Verified != 1 {
		t.Fatal("unexpected aggregate preview")
	}
	for _, raw := range []string{p.Anchor.Scope.AssetID, p.Anchor.Scope.SubjectID, p.Anchor.ProviderVersionID,
		fixture.pin.Checkpoint.SHA256, later.item.PendingSHA256} {
		if strings.Contains(output.String(), raw) {
			t.Fatal("preview leaked a private locator")
		}
	}

	stale := fixture.pin
	stale.Checkpoint.Generation--
	writeFixturePin(t, fixture.config.pinFile, stale)
	output.Reset()
	diagnostics.Reset()
	if code := run(t.Context(), []string{"preview"}, getenv, &output, &diagnostics, nil); code != 1 || output.Len() != 0 {
		t.Fatal("stale external expected checkpoint was accepted")
	}
}

type fakeOwner struct {
	trace      []string
	beginState string
	ready      bool
}

func (owner *fakeOwner) Begin(context.Context, restorePlan) (string, error) {
	owner.trace = append(owner.trace, "begin")
	return owner.beginState, nil
}
func (owner *fakeOwner) Reapply(_ context.Context, _ restorePlan, _ string, proof *providerObservation) (string, error) {
	owner.trace = append(owner.trace, "reapply")
	if proof == nil {
		return tombstoned, nil
	}
	return reconciled, nil
}
func (owner *fakeOwner) Finish(context.Context, restorePlan) (string, error) {
	owner.trace = append(owner.trace, "finish")
	return released, nil
}
func (owner *fakeOwner) Ready(context.Context, restorePlan) (bool, error) {
	owner.trace = append(owner.trace, "ready")
	return owner.ready, nil
}

type fakeProvider func(context.Context, mediaerasurejournal.Status) (string, time.Time, error)

func (provider fakeProvider) VerifySignatureOriginalRestore(ctx context.Context, status mediaerasurejournal.Status) (string, time.Time, error) {
	return provider(ctx, status)
}

func TestRestoreCommitsQuarantineBeforeFreshVerifiedOnlyProviderProof(t *testing.T) {
	fixture := fixtureSource(t, false)
	plan, err := fixture.source.plan(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	owner := &fakeOwner{beginState: quarantined, ready: true}
	provider := fakeProvider(func(_ context.Context, status mediaerasurejournal.Status) (string, time.Time, error) {
		owner.trace = append(owner.trace, "provider")
		if status.Verified == nil {
			t.Fatal("PENDING asset reached provider proof")
		}
		return strings.Repeat("c", 64), time.Now(), nil
	})
	checkPin := func(context.Context) error {
		owner.trace = append(owner.trace, "pin")
		return nil
	}
	result, err := applyRestore(t.Context(), plan, owner, provider, checkPin)
	if err != nil || result.Status != quarantined || result.ProviderReconciled != 1 || result.LocalTombstones != 1 ||
		!reflect.DeepEqual(owner.trace, []string{"pin", "begin", "provider", "reapply", "reapply", "pin"}) {
		t.Fatalf("quarantine sequence or latest PENDING protection failed: %v %v", owner.trace, err)
	}

	plan.entries = plan.entries[:1]
	plan.pending = 0
	owner.trace = nil
	result, err = applyRestore(t.Context(), plan, owner, provider, checkPin)
	if err != nil || result.Status != released ||
		!reflect.DeepEqual(owner.trace, []string{"pin", "begin", "provider", "reapply", "pin", "finish", "ready", "pin"}) {
		t.Fatalf("fresh proof or serving gate was bypassed: %v %v", owner.trace, err)
	}
	owner.ready = false
	if result, err := applyRestore(t.Context(), plan, owner, provider, checkPin); !errors.Is(err, errRestoreBlocked) || result.Status == released {
		t.Fatal("failed owner readiness still signaled release")
	}

	owner.beginState = released
	owner.trace = nil
	if result, err := applyRestore(t.Context(), plan, owner, nil, checkPin); !errors.Is(err, errRestoreBlocked) ||
		result.Status != blocked || !reflect.DeepEqual(owner.trace, []string{"pin", "begin"}) {
		t.Fatalf("previously released restore reused stale proof: %v %v", owner.trace, err)
	}
}

func TestRestoreBlocksPinChangesBeforeOwnerFinish(t *testing.T) {
	owner := &fakeOwner{beginState: quarantined, ready: true}
	checks := 0
	result, err := applyRestore(t.Context(), restorePlan{}, owner, nil, func(context.Context) error {
		checks++
		if checks > 1 {
			return errRestoreBlocked
		}
		return nil
	})
	if !errors.Is(err, errRestoreBlocked) || result.Status != quarantined || !reflect.DeepEqual(owner.trace, []string{"begin"}) {
		t.Fatal("changing external pin permitted owner release")
	}
	if scratchDatabaseName("planext4u_local") || scratchHost("192.0.2.12") || !scratchDatabaseName("p4u_media_restore_test") {
		t.Fatal("scratch driver accepted a live or remote database")
	}
}

type fakePendingProvider func(context.Context, mediaerasurejournal.PendingReceipt) (mediaerasurejournal.Verified, error)

func (provider fakePendingProvider) VerifyPendingSignatureOriginalRestore(ctx context.Context, pending mediaerasurejournal.PendingReceipt) (mediaerasurejournal.Verified, error) {
	return provider(ctx, pending)
}

func (provider fakePendingProvider) VerifySignatureOriginalRestore(context.Context, mediaerasurejournal.Status) (string, time.Time, error) {
	return "", time.Time{}, errRestoreBlocked
}

func TestPendingObservationRequiresExactPinnedQuarantine(t *testing.T) {
	f := fixtureSource(t, false)
	ctx := t.Context()
	plan, err := f.source.plan(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var sum string
	for _, entry := range plan.entries {
		if entry.status.Verified == nil {
			sum = entry.status.Pending.SHA256
		} else if _, ok := plan.pendingEntry(entry.status.Pending.SHA256); ok {
			t.Fatal("verified receipt was admitted as pending")
		}
	}
	entry, found := plan.pendingEntry(sum)
	if !found {
		t.Fatal("latest exact pending receipt absent")
	}
	calls := 0
	guarded := false
	provider := fakePendingProvider(func(_ context.Context, pending mediaerasurejournal.PendingReceipt) (mediaerasurejournal.Verified, error) {
		calls++
		if !guarded || pending != entry.status.Pending {
			t.Fatal("provider read escaped the exact owner fence")
		}
		return mediaerasurejournal.Verified{Lookup: pending.Pending.Lookup(), PendingSHA256: pending.SHA256,
			ObservedAt: pending.Pending.AuthorizedAt.Add(time.Second), ProofSHA256: strings.Repeat("c", 64)}, nil
	})
	guard := func(ctx context.Context, pin restorePin, inventory string, apply func(context.Context) error) error {
		if pin != plan.pin || inventory != plan.inventory {
			t.Fatal("guard queried a different incident")
		}
		guarded = true
		defer func() { guarded = false }()
		return apply(ctx)
	}
	check := func(ctx context.Context) error {
		_, err := f.source.plan(ctx)
		return err
	}
	denied := func(context.Context, restorePin, string, func(context.Context) error) error { return errRestoreBlocked }
	if result, err := observePending(ctx, plan, entry, provider, denied, check); err == nil || calls != 0 || result.RecoverablePending != 0 {
		t.Fatal("provider ran without the committed quarantine")
	}
	if result, err := observePending(ctx, plan, entry, provider, guard, check); err != nil || calls != 1 || result.Status != quarantined || result.RecoverablePending != 1 {
		t.Fatalf("safe observation did not retain quarantine: %v", err)
	}
	status, err := f.source.journal.Read(ctx, entry.status.Pending.Pending.Lookup())
	if err != nil || status.Verified != nil {
		t.Fatal("diagnostic published a journal receipt", err)
	}
	checks := 0
	if result, err := observePending(ctx, plan, entry, provider, guard, func(context.Context) error {
		checks++
		if checks == 2 {
			return errRestoreBlocked
		}
		return nil
	}); err == nil || result.RecoverablePending != 0 {
		t.Fatal("changing pin preserved a successful diagnostic")
	}
}
