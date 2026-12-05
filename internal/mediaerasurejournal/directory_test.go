package mediaerasurejournal

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const journalID = "45f236ce-470e-47ac-ac52-70ed9cb60058"

func fixturePending() Pending {
	observed := time.Date(2026, 3, 12, 10, 30, 0, 532000000, time.UTC)
	change := "change-" + strings.Repeat("a", 64)
	return Pending{
		Anchor: Anchor{
			Scope: Scope{
				TenantID:    "26507830-d34f-4a0c-91f3-2ccbd25c377d",
				Country:     "IN",
				SubjectID:   "e73b8e84-429c-41e2-9ffd-4d71e6ddd93c",
				AssetID:     "b8fe5c26-0137-407c-a9b5-dfe13142389f",
				NamespaceID: "e7ae58d9-cb5d-4397-95f4-a53d922ae62e",
			},
			Cohort:            CohortUnusedDeliverySignature,
			ResourceID:        "cc067921-04ca-4918-a7ac-5e74d62d98cf",
			OriginalChangeID:  change,
			RetainedRevision:  3,
			TombstoneRevision: 4,
			NamespaceSHA256:   strings.Repeat("b", 64),
			ProviderVersionID: "synthetic-original/9d==",
			ProviderSHA256:    strings.Repeat("c", 64),
			LastRetainedAt:    observed.Add(-48 * time.Hour),
			UploadExpiresAt:   observed.Add(-72 * time.Hour),
		},
		ApprovalChangeID: change,
		PolicyRevision:   1,
		EvidenceID:       "47ae4168-2e4e-4c00-a148-6017c16a757c",
		CatalogSHA256:    strings.Repeat("d", 64),
		AuthorizedAt:     observed,
		CutoffAt:         observed.Add(-24 * time.Hour),
	}
}

func fixtureVerified(p PendingReceipt) Verified {
	return Verified{
		Lookup: p.Pending.Lookup(), PendingSHA256: p.SHA256,
		ObservedAt: p.Pending.AuthorizedAt.Add(time.Second), ProofSHA256: strings.Repeat("e", 64),
	}
}

func provisioned(t *testing.T) (string, []byte, *Directory) {
	t.Helper()
	path := privateFixtureDirectory(t)
	key := bytes.Repeat([]byte{5}, 32)
	if err := ProvisionDirectory(t.Context(), path, journalID, key); err != nil {
		t.Fatal(err)
	}
	d, err := OpenDirectory(t.Context(), path, journalID, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return path, key, d
}

func privateFixtureDirectory(t *testing.T) string {
	t.Helper()
	path := t.TempDir()
	if err := os.Chmod(path, 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func mustPending(t *testing.T, d Journal, p Pending) PendingReceipt {
	t.Helper()
	receipt, err := d.AppendPending(t.Context(), p)
	if err != nil || receipt.Pending != p.normalized() || !validDigest(receipt.SHA256) {
		t.Fatalf("pending append failed: %v", err)
	}
	return receipt
}

func TestDirectoryExactReceiptsSurviveRestart(t *testing.T) {
	path, key, first := provisioned(t)
	p := fixturePending()
	if _, err := first.Read(t.Context(), p.Lookup()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty exact lookup: %v", err)
	}
	v := fixtureVerified(PendingReceipt{Pending: p, SHA256: strings.Repeat("f", 64)})
	if _, err := first.AppendVerified(t.Context(), v); !errors.Is(err, ErrConflict) {
		t.Fatalf("completion without pending: %v", err)
	}
	pending := mustPending(t, first, p)
	status, err := first.Read(t.Context(), p.Lookup())
	if err != nil || status.Pending != pending || status.Verified != nil {
		t.Fatalf("pending status failed: %v", err)
	}

	v = fixtureVerified(pending)
	for _, altered := range []Verified{
		{Lookup: v.Lookup, PendingSHA256: strings.Repeat("f", 64), ObservedAt: v.ObservedAt, ProofSHA256: v.ProofSHA256},
		{Lookup: v.Lookup, PendingSHA256: v.PendingSHA256, ObservedAt: p.AuthorizedAt.Add(-time.Second), ProofSHA256: v.ProofSHA256},
	} {
		if _, err := first.AppendVerified(t.Context(), altered); !errors.Is(err, ErrConflict) {
			t.Fatalf("accepted mismatched completion: %v", err)
		}
	}
	completed, err := first.AppendVerified(t.Context(), v)
	if err != nil || completed.Verified != v || !validDigest(completed.SHA256) || completed.SHA256 == pending.SHA256 {
		t.Fatalf("verified append failed: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	second, err := OpenDirectory(t.Context(), path, journalID, key)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	// A representation-only change produces the same canonical receipt.
	p.AuthorizedAt = p.AuthorizedAt.In(time.FixedZone("IST", 5*3600+1800))
	if retry := mustPending(t, second, p); retry != pending {
		t.Fatal("pending digest changed on exact retry")
	}
	if retry, err := second.AppendVerified(t.Context(), v); err != nil || retry != completed {
		t.Fatalf("verified receipt changed on exact retry: %v", err)
	}
	if status, err := second.Read(t.Context(), p.Lookup()); err != nil || status.Pending != pending ||
		status.Verified == nil || *status.Verified != completed {
		t.Fatalf("restart did not recover linked receipts: %v", err)
	}
	v.ProofSHA256 = strings.Repeat("f", 64)
	if _, err := second.AppendVerified(t.Context(), v); !errors.Is(err, ErrConflict) {
		t.Fatalf("completion was replaceable: %v", err)
	}

	entries, err := os.ReadDir(path)
	if err != nil || len(entries) != 5 {
		t.Fatalf("expected identity, anchor, revision binding and two receipts: %v", err)
	}
	for _, entry := range entries {
		contents, err := os.ReadFile(filepath.Join(path, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		for _, private := range []string{p.Anchor.Scope.SubjectID, p.Anchor.Scope.AssetID, p.Anchor.ResourceID,
			p.Anchor.ProviderVersionID, p.Anchor.ProviderSHA256, p.ApprovalChangeID} {
			if strings.Contains(entry.Name(), private) || bytes.Contains(contents, []byte(private)) {
				t.Fatal("journal exposed receipt data in its filenames or raw bytes")
			}
		}
	}
}

func TestDirectoryConflictsCannotForkScopeOrApproval(t *testing.T) {
	_, _, d := provisioned(t)
	p := fixturePending()
	original := mustPending(t, d, p)
	for label, alter := range map[string]func(*Pending){
		"tenant":            func(p *Pending) { p.Anchor.Scope.TenantID = p.Anchor.Scope.AssetID },
		"country":           func(p *Pending) { p.Anchor.Scope.Country = "NG" },
		"subject":           func(p *Pending) { p.Anchor.Scope.SubjectID = p.Anchor.Scope.AssetID },
		"task":              func(p *Pending) { p.Anchor.ResourceID = p.Anchor.Scope.AssetID },
		"namespace":         func(p *Pending) { p.Anchor.Scope.NamespaceID = p.Anchor.Scope.AssetID },
		"descriptor":        func(p *Pending) { p.Anchor.NamespaceSHA256 = strings.Repeat("f", 64) },
		"original approval": func(p *Pending) { p.Anchor.OriginalChangeID = "change-" + strings.Repeat("f", 64) },
		"provider version":  func(p *Pending) { p.Anchor.ProviderVersionID = "another-version" },
		"provider checksum": func(p *Pending) { p.Anchor.ProviderSHA256 = strings.Repeat("f", 64) },
	} {
		t.Run(label, func(t *testing.T) {
			altered := p
			altered.ApprovalChangeID = "change-" + strings.Repeat("e", 64)
			altered.PolicyRevision++
			alter(&altered)
			if _, err := d.AppendPending(t.Context(), altered); !errors.Is(err, ErrConflict) {
				t.Fatalf("immutable anchor was forkable: %v", err)
			}
		})
	}
	foreign := p.Lookup()
	foreign.Scope.Country = "NG"
	if status, err := d.Read(t.Context(), foreign); !errors.Is(err, ErrConflict) || status != (Status{}) {
		t.Fatalf("foreign lookup returned receipt data: %v", err)
	}
	changed := p
	changed.CutoffAt = p.CutoffAt.Add(time.Minute)
	if _, err := d.AppendPending(t.Context(), changed); !errors.Is(err, ErrConflict) {
		t.Fatalf("pending cutoff changed: %v", err)
	}
	changed = p
	changed.ApprovalChangeID = "change-" + strings.Repeat("f", 64)
	if _, err := d.AppendPending(t.Context(), changed); !errors.Is(err, ErrConflict) {
		t.Fatalf("executing approval changed within the same revision: %v", err)
	}
	changed.PolicyRevision++
	changed.CutoffAt = p.CutoffAt.Add(time.Minute)
	newApproval := mustPending(t, d, changed)
	foreignCompletion := fixtureVerified(original)
	foreignCompletion.Lookup = changed.Lookup()
	if _, err := d.AppendVerified(t.Context(), foreignCompletion); !errors.Is(err, ErrConflict) {
		t.Fatalf("completion from another approval was accepted: %v", err)
	}
	if newApproval.SHA256 == original.SHA256 {
		t.Fatal("new approval did not get an independent pending digest")
	}
}

func TestDirectoryRejectsUnprovisionedSwappedAndCorruptMount(t *testing.T) {
	path, key, d := provisioned(t)
	p := fixturePending()
	pending := mustPending(t, d, p)
	other := privateFixtureDirectory(t)
	if _, err := OpenDirectory(t.Context(), other, journalID, key); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("opened unprovisioned directory: %v", err)
	}
	if _, err := OpenDirectory(t.Context(), path, p.Anchor.Scope.AssetID, key); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("opened with wrong journal identity: %v", err)
	}
	if _, err := OpenDirectory(t.Context(), path, journalID, bytes.Repeat([]byte{6}, 32)); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("opened with wrong key: %v", err)
	}
	if err := ProvisionDirectory(t.Context(), path, journalID, key); err != nil {
		t.Fatalf("provision exact mount retry changed existing state: %v", err)
	}
	if err := os.WriteFile(filepath.Join(other, "nonempty"), []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ProvisionDirectory(t.Context(), other, journalID, key); !errors.Is(err, ErrConflict) {
		t.Fatalf("stamped nonempty directory: %v", err)
	}
	if _, err := d.AppendVerified(t.Context(), fixtureVerified(pending)); err != nil {
		t.Fatal(err)
	}
	pendingPath := filepath.Join(path, receiptName(p.Lookup(), "pending"))
	if err := os.Remove(pendingPath); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Read(t.Context(), p.Lookup()); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("orphaned verification was mistaken for absence: %v", err)
	}
	if _, err := d.AppendPending(t.Context(), p); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("append rewrote missing prerequisite of a verification: %v", err)
	}

	moved := filepath.Join(t.TempDir(), "displaced-mount")
	if err := os.Rename(path, moved); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = os.Remove(path)
		_ = os.Rename(moved, path)
	}()
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := ProvisionDirectory(t.Context(), path, journalID, key); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Read(t.Context(), p.Lookup()); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("open journal accepted a replaced directory: %v", err)
	}
}

func TestDirectoryRejectsRelocatedAuthenticatedReceiptAndBadInputs(t *testing.T) {
	path, _, d := provisioned(t)
	p := fixturePending()
	pending := mustPending(t, d, p)
	rawPending, err := os.ReadFile(filepath.Join(path, receiptName(p.Lookup(), "pending")))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, receiptName(p.Lookup(), "verified")), rawPending, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Read(t.Context(), p.Lookup()); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("authenticated ciphertext accepted at a different phase: %v", err)
	}
	if _, err := d.AppendVerified(t.Context(), fixtureVerified(pending)); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("corrupt receipt replaced: %v", err)
	}
	for label, alter := range map[string]func(*Pending){
		"namespace UUID": func(p *Pending) { p.Anchor.Scope.NamespaceID = "s3://bucket/" },
		"version ID":     func(p *Pending) { p.Anchor.ProviderVersionID = "null" },
		"URL":            func(p *Pending) { p.Anchor.ProviderVersionID = "https://example.invalid/path" },
		"provider hash":  func(p *Pending) { p.Anchor.ProviderSHA256 = "" },
		"cohort":         func(p *Pending) { p.Anchor.Cohort = "IDENTITY_DOCUMENT" },
		"revision":       func(p *Pending) { p.Anchor.TombstoneRevision++ },
		"future cutoff":  func(p *Pending) { p.CutoffAt = p.AuthorizedAt.Add(time.Second) },
		"young asset":    func(p *Pending) { p.Anchor.LastRetainedAt = p.CutoffAt.Add(time.Second) },
		"live grant":     func(p *Pending) { p.Anchor.UploadExpiresAt = p.AuthorizedAt.Add(time.Second) },
	} {
		t.Run(label, func(t *testing.T) {
			changed := p
			alter(&changed)
			if _, err := d.AppendPending(t.Context(), changed); !errors.Is(err, ErrInvalid) {
				t.Fatalf("accepted invalid authority: %v", err)
			}
		})
	}
}

func TestDirectoryConcurrentExactRetriesAndInterruptedAppend(t *testing.T) {
	path, _, d := provisioned(t)
	p := fixturePending()
	// Simulate interruption after the authenticated anchor became durable but
	// before publishing an approval or pending receipt.
	if err := d.put(anchorName(p.Anchor.Scope.AssetID), p.Anchor); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, ".tmp-interrupted"), []byte("incomplete"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Read(t.Context(), p.Lookup()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("interrupted append changed exact absence: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := d.AppendPending(ctx, p); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled append ignored cancellation: %v", err)
	}

	var wait sync.WaitGroup
	for range 12 {
		wait.Go(func() {
			pending, err := d.AppendPending(t.Context(), p)
			if err != nil {
				t.Errorf("concurrent pending append: %v", err)
				return
			}
			if _, err := d.AppendVerified(t.Context(), fixtureVerified(pending)); err != nil {
				t.Errorf("concurrent verified append: %v", err)
			}
		})
	}
	wait.Wait()
	if status, err := d.Read(t.Context(), p.Lookup()); err != nil || status.Verified == nil {
		t.Fatalf("lost verified receipt during retries: %v", err)
	}
}
