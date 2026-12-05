//go:build integration && (linux || darwin)

package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
	"github.com/yazhsab/planext4u-backend/internal/photorecoveryfixture"
)

func exerciseTerminalPhotoExactErasure(t *testing.T, ctx context.Context, f photoSourceFixture,
	wirePath string, state photorecoveryfixture.State, plan originalRecoveryResult,
	command func(string, int) originalRecoveryResult, providerLoads *int, advanceClock func(),
	renewReview func(ed25519.PrivateKey), reviewer ed25519.PrivateKey) {
	t.Helper()
	const reserve, erase = "reserve-terminal-photo-erasure", "erase-terminal-photo"
	write := func(path string, data []byte) {
		t.Helper()
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	read := func(path string) []byte {
		t.Helper()
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return body
	}
	writeState := func(value photorecoveryfixture.State) {
		t.Helper()
		if err := photorecoveryfixture.Save(wirePath, value); err != nil {
			t.Fatal(err)
		}
	}
	readState := func() photorecoveryfixture.State {
		t.Helper()
		value, err := photorecoveryfixture.Load(wirePath)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	assertFenced := func() {
		t.Helper()
		source, err := openPhotoPinnedSource(ctx, f.config)
		if err != nil {
			t.Fatal(err)
		}
		defer source.close()
		if _, err := source.store.PinnedLatest(ctx, f.pin); err == nil {
			t.Fatal("ordinary restore admitted a protected terminal erasure")
		}
		if _, err := source.store.PinnedRestoreLatest(ctx, f.pin); err == nil {
			t.Fatal("staged photo recovery admitted a different terminal cohort")
		}
	}

	planPath := f.env["TERMINAL_ERASURE_PLAN_FILE"]
	seedPath := filepath.Join(filepath.Dir(planPath), "terminal-checkpoint-signer")
	receiptPath := filepath.Join(filepath.Dir(planPath), "terminal-erasure-receipt")
	state.TerminalErasure = true
	writeState(state)
	command(reserve, 2)
	command(erase, 2)
	f.env["TERMINAL_ERASURE_EXECUTION_ENABLED"] = "true"
	f.env["TERMINAL_ERASURE_RECEIPT_FILE"] = receiptPath
	command(erase, 1)
	if *providerLoads != 0 || readState().Requests != state.Requests {
		t.Fatal("an unreserved plan reached the provider")
	}

	delete(f.env, "TERMINAL_ERASURE_RECEIPT_FILE")
	f.env["RECOVERY_SIGNING_SEED_FILE"] = seedPath
	write(seedPath, bytes.Repeat([]byte{71}, ed25519.SeedSize))
	command(reserve, 1)
	write(seedPath, bytes.Repeat([]byte{7}, ed25519.SeedSize))
	originalPlan := read(planPath)
	var drifted terminalPhotoErasurePlan
	if err := json.Unmarshal(originalPlan, &drifted); err != nil {
		t.Fatal(err)
	}
	drifted.Processed.PayloadVersions++
	changed, err := json.Marshal(drifted)
	if err != nil {
		t.Fatal(err)
	}
	write(planPath, changed)
	command(reserve, 1)
	write(planPath, originalPlan)
	for range 2 {
		got := command(reserve, 3)
		if got.Status != "TERMINAL_ERASURE_RESERVED" || got.ProofSHA256 != plan.ProofSHA256 || got.InventorySHA256 != plan.InventorySHA256 {
			t.Fatal("reservation did not preserve the reviewed plan")
		}
	}
	assertFenced()
	if *providerLoads != 0 || readState().Requests != state.Requests {
		t.Fatal("checkpoint signer reached the provider")
	}

	f.env["TERMINAL_ERASURE_RECEIPT_FILE"] = receiptPath
	command(erase, 2)
	delete(f.env, "RECOVERY_SIGNING_SEED_FILE")
	drifted.Processed.PayloadVersions--
	drifted.ApprovalID = "115cfd78-eae6-404d-bbe2-a2d9184813e4"
	changed, err = json.Marshal(drifted)
	if err != nil {
		t.Fatal(err)
	}
	write(planPath, changed)
	command(erase, 1)
	write(planPath, originalPlan)
	write(receiptPath, []byte("untrusted receipt"))
	command(erase, 1)
	if err := os.Remove(receiptPath); err != nil {
		t.Fatal(err)
	}
	if *providerLoads != 0 || readState().Requests != state.Requests {
		t.Fatal("a changed plan or conflicting receipt reached the provider")
	}

	mismatched := state
	mismatched.Objects = append([]photorecoveryfixture.Object(nil), state.Objects...)
	mismatched.Objects[1].History = mismatched.Objects[1].History[:1]
	writeState(mismatched)
	command(erase, 1)
	if readState().Deletes != 0 {
		t.Fatal("provider accepted an out-of-order missing marker")
	}

	state.LoseReply = "DELETE:PROCESSED"
	writeState(state)
	command(erase, 1)
	if _, err := os.Lstat(receiptPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("uncertain deletion produced a receipt", err)
	}
	partial := readState()
	if partial.Deletes != 1 || partial.Puts != 0 || partial.LostReply != state.LoseReply ||
		len(partial.Objects[1].History) != 1 || !partial.Objects[1].History[0].DeleteMarker {
		t.Fatal("payload deletion did not survive the lost reply")
	}
	loadsBefore := *providerLoads
	advanceClock()
	command(erase, 1)
	alternative := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{47}, ed25519.SeedSize))
	defer clear(alternative)
	renewReview(alternative)
	command(erase, 1)
	if *providerLoads != loadsBefore || readState().Requests != partial.Requests {
		t.Fatal("expired or substituted approval reached the provider")
	}
	renewReview(reviewer)

	completed := command(erase, 3)
	receipt := read(receiptPath)
	retry := command(erase, 3)
	finished := readState()
	if completed.Status != "TERMINAL_VERSIONS_ERASED_RESTORE_FENCED" || !validSHA(completed.ProofSHA256) ||
		completed.ProofSHA256 != retry.ProofSHA256 || completed.InventorySHA256 != plan.InventorySHA256 ||
		finished.Deletes != 2 || finished.Puts != 0 ||
		len(finished.Objects[0].History) != 0 || len(finished.Objects[1].History) != 0 || !bytes.Equal(receipt, read(receiptPath)) {
		t.Fatal("renewed approval did not finish the exact erasure once")
	}
	var published terminalPhotoErasureReceipt
	if json.Unmarshal(receipt, &published) != nil || published.Intent.PlanSHA256 != plan.ProofSHA256 ||
		published.ProofSHA256 != completed.ProofSHA256 || published.ProofSHA256 != media.TerminalPhotoErasureProofSHA256(published.Intent) {
		t.Fatal("private receipt did not bind the exact protected erasure")
	}
	assertFenced()
	t.Log("terminal CLI erased two exact synthetic versions, renewed expired authority after a lost reply and kept restore fenced")

	const verify = "verify-terminal-photo-erasure"
	command(verify, 2)
	f.env["TERMINAL_ERASURE_VERIFICATION_ENABLED"] = "true"
	f.env["RECOVERY_SIGNING_SEED_FILE"] = seedPath
	loadsBefore = *providerLoads
	write(receiptPath, []byte("untrusted completion"))
	command(verify, 1)
	write(receiptPath, receipt)
	write(seedPath, bytes.Repeat([]byte{71}, ed25519.SeedSize))
	command(verify, 1)
	write(seedPath, bytes.Repeat([]byte{7}, ed25519.SeedSize))
	if current := readState(); current.Requests != finished.Requests || *providerLoads != loadsBefore {
		t.Fatal("invalid receipt or signer reached the provider")
	}
	driftedStorage := finished
	driftedStorage.Objects = append([]photorecoveryfixture.Object(nil), finished.Objects...)
	driftedStorage.Objects[1].History = partial.Objects[1].History
	writeState(driftedStorage)
	command(verify, 1)

	source, err := openPhotoPinnedSource(ctx, f.config)
	if err != nil {
		t.Fatal(err)
	}
	defer source.close()
	if _, err := source.store.ReadTerminalPhotoErasureVerification(ctx, published.Intent); err == nil {
		t.Fatal("nonempty provider was sealed as erased")
	}
	// Restore only the disposable wire fixture to the previously verified
	// state. A real provider version must never be reintroduced for a probe.
	clean := readState()
	clean.Objects = finished.Objects
	writeState(clean)
	sealed := command(verify, 3)
	observed, err := source.store.ReadTerminalPhotoErasureVerification(ctx, published.Intent)
	if err != nil || sealed.Status != "TERMINAL_ERASURE_VERIFIED_RESTORE_FENCED" ||
		sealed.InventorySHA256 != plan.InventorySHA256 || sealed.ProofSHA256 != observed.SHA256() ||
		observed.ReceiptSHA256 != terminalPhotoDigest(receipt) {
		t.Fatal("the independent head did not bind the exact read-only verification", err)
	}
	afterSeal := readState()
	sealRetry := command(verify, 3)
	if current := readState(); current.Requests <= afterSeal.Requests || current.Deletes != 2 || current.Puts != 0 ||
		sealRetry != sealed || *providerLoads != loadsBefore || !bytes.Equal(receipt, read(receiptPath)) {
		t.Fatal("verification retry failed to re-observe, changed the proof, or used mutation authority")
	}

	delete(f.env, "RECOVERY_SIGNING_SEED_FILE")
	beforeReplay := readState()
	command(erase, 1)
	if current := readState(); current.Requests != beforeReplay.Requests || *providerLoads != loadsBefore {
		t.Fatal("the executor obtained provider access after verification was sealed")
	}
	headPath := filepath.Join(f.config.storeDir, "checkpoint.latest")
	signedHead := read(headPath)
	modified := bytes.Replace(signedHead, []byte(observed.ReceiptSHA256), []byte(strings.Repeat("f", 64)), 1)
	if bytes.Equal(signedHead, modified) {
		t.Fatal("verification digest absent from protected head")
	}
	write(headPath, modified)
	if _, err := source.store.ReadTerminalPhotoErasureVerification(ctx, published.Intent); !errors.Is(err, mediaerasurejournal.ErrIntegrity) {
		t.Fatal("modified verification survived protected head authentication", err)
	}
	write(headPath, signedHead)
	assertFenced()
	f.env["PHOTO_RECOVERY_ENABLED"] = "true"
	for phase, message := range map[string]string{
		"preview-photo":            "independent photo checkpoint does not reconcile",
		"reconcile-photo-recovery": "staged photo successor does not reconcile",
	} {
		var output, diagnostic bytes.Buffer
		if code := run(ctx, []string{phase}, f.getenv, &output, &diagnostic, nil); code != 1 ||
			output.Len() != 0 || !strings.Contains(diagnostic.String(), message) {
			t.Fatal("restore operator failed to reject the verified terminal head", phase, code, diagnostic.String())
		}
	}
	t.Log("read-only verification rejected drift, sealed the exact receipt and blocked mutation retries while restore remained fenced")
}
