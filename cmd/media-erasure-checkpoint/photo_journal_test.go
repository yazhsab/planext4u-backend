//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

func TestPhotoCheckpointCommandRequiresExplicitCohortAndProtectsBothVersions(t *testing.T) {
	f := checkpointFixture(t)
	f.env["JOURNAL_COHORT"] = "unused_delivery_photo"
	if invoke(t, f, "provision") != 2 || requireEmpty(f.env["JOURNAL_DIR"]) != nil || requireEmpty(f.env["STORE_DIR"]) != nil {
		t.Fatal("invalid cohort initialized storage")
	}
	f.env["JOURNAL_COHORT"] = string(mediaerasurejournal.CohortUnusedDeliveryPhoto)
	if invoke(t, f, "provision") != 0 {
		t.Fatal("explicit photo checkpoint provisioning failed")
	}
	headPath := filepath.Join(f.env["STORE_DIR"], "checkpoint.latest")
	before, err := os.ReadFile(headPath)
	if err != nil {
		t.Fatal(err)
	}
	f.env["JOURNAL_COHORT"] = ""
	if invoke(t, f, "provision") != 1 || invoke(t, f, "serve") != 1 {
		t.Fatal("default signature mode adopted a photo journal")
	}
	after, err := os.ReadFile(headPath)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("wrong cohort replaced protected history", err)
	}
	photoPath := f.env["JOURNAL_DIR"]
	f.env["JOURNAL_DIR"] = fixtureDirectory(t)
	if err := mediaerasurejournal.ProvisionDirectory(t.Context(), f.env["JOURNAL_DIR"], testJournalID, f.journalKey); err != nil {
		t.Fatal(err)
	}
	if invoke(t, f, "provision") != 1 || invoke(t, f, "serve") != 1 {
		t.Fatal("a valid signature mount adopted the independently retained photo checkpoint")
	}
	f.env["JOURNAL_DIR"] = photoPath
	f.env["JOURNAL_COHORT"] = string(mediaerasurejournal.CohortUnusedDeliveryPhoto)
	if invoke(t, f, "provision") != 0 {
		t.Fatal("photo provisioning retry failed")
	}
	journal, err := mediaerasurejournal.OpenDeliveryPhotoDirectory(t.Context(), f.env["JOURNAL_DIR"], testJournalID, f.journalKey)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	p := commandPending()
	p.Anchor.Cohort = mediaerasurejournal.CohortUnusedDeliveryPhoto
	p.Anchor.PhotoBundle = mediaerasurejournal.PhotoBundleAnchor{OrderID: "1401f50a-cb8c-4f0f-b9b9-ec56a87cc360", CustomerID: "60d821bc-50b6-4886-9a54-e032233a423a", UsedPhotoID: "f76bc6e1-1c7d-4982-95b3-959e45a798c0", ProcessingVersion: "private-v1", DerivedVersionID: "synthetic-derived/v2==", DerivedSHA256: strings.Repeat("f", 64)}
	pending, err := journal.AppendPending(t.Context(), p)
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	result := make(chan int, 1)
	var output, diagnostic bytes.Buffer
	go func() { result <- run(ctx, []string{"serve"}, f.lookup, &output, &diagnostic) }()
	select {
	case code := <-result:
		t.Fatalf("photo checkpoint authority exited early: %d", code)
	case <-waitSocket(t, f.env["SOCKET"], 0o600):
	case <-time.After(5 * time.Second):
		t.Fatal("photo checkpoint socket unavailable")
	}
	public := ed25519.NewKeyFromSeed(f.seed).Public().(ed25519.PublicKey)
	client, err := mediaerasurejournal.NewProtectionClient(f.env["SOCKET"], f.req, public)
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseIdleConnections()
	descriptor := f.env["JOURNAL_DESCRIPTOR_SHA256"]
	if err := client.ProtectReceipt(t.Context(), testJournalID, descriptor, p.Lookup(), pending.SHA256, ""); err != nil {
		t.Fatal(err)
	}
	store, err := mediaerasurejournal.OpenCheckpointStore(t.Context(), f.env["STORE_DIR"], testJournalID, descriptor, public)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	head, ref, err := store.Latest(t.Context())
	if err != nil || ref.Generation != 2 || head.Checkpoint.Cohort != mediaerasurejournal.CohortUnusedDeliveryPhoto || head.Checkpoint.VerifiedCount != 0 {
		t.Fatalf("pending bundle was not independently checkpointed: %+v %v", head, err)
	}
	verified, err := journal.AppendVerified(t.Context(), mediaerasurejournal.Verified{Lookup: p.Lookup(), PendingSHA256: pending.SHA256, ObservedAt: p.AuthorizedAt.Add(time.Second), ProofSHA256: strings.Repeat("e", 64)})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := client.ProtectReceipt(t.Context(), testJournalID, descriptor, p.Lookup(), pending.SHA256, verified.SHA256); err != nil {
			t.Fatal(err)
		}
	}
	head, ref, err = store.Latest(t.Context())
	if err != nil || ref.Generation != 3 || head.Checkpoint.Cohort != mediaerasurejournal.CohortUnusedDeliveryPhoto || head.Checkpoint.VerifiedCount != 1 {
		t.Fatalf("verified bundle or exact retry changed checkpoint lineage: %+v %v", head, err)
	}
	if other, err := mediaerasurejournal.OpenDirectory(t.Context(), f.env["JOURNAL_DIR"], testJournalID, f.journalKey); !errors.Is(err, mediaerasurejournal.ErrIntegrity) {
		if other != nil {
			other.Close()
		}
		t.Fatalf("signature journal unexpectedly accepted photo records: %v", err)
	}
	stop()
	select {
	case code := <-result:
		if code != 0 || diagnostic.Len() != 0 || output.String() != "checkpoint authority listening\n" {
			t.Fatal("photo checkpoint authority did not shut down cleanly", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("photo checkpoint authority did not stop")
	}
}
