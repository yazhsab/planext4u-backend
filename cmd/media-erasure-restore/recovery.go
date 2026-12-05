//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

type recoveryResult struct {
	Status              string                            `json:"status"`
	SuccessorCheckpoint mediaerasurejournal.CheckpointRef `json:"successor_checkpoint"`
}

func runRecoverPending(ctx context.Context, value func(string) string, source *pinnedSource, provider providerVerifier,
	output, diagnostics io.Writer) int {
	sum := value("PENDING_RECEIPT_SHA256")
	if !validSHA(sum) {
		fmt.Fprintln(diagnostics, "an exact pending receipt digest is required")
		return 2
	}
	signer, err := loadRecoverySigner(value, source.config)
	if err != nil {
		fmt.Fprintln(diagnostics, "invalid independent recovery signing credential")
		return 2
	}
	defer clear(signer)
	authority, err := mediaerasurejournal.NewProtectionAuthority(source.journal, source.store, source.config.maxFiles, signer)
	if err != nil {
		fmt.Fprintln(diagnostics, "independent checkpoint recovery unavailable")
		return 1
	}
	pending, err := source.recoveryPending(ctx, sum)
	if err != nil {
		fmt.Fprintln(diagnostics, "pending receipt absent from the recovery inventory")
		return 1
	}
	if provider == nil {
		configured, err := configureRestoreProvider(value, source.config, source.pin)
		if err != nil || configured == nil {
			fmt.Fprintln(diagnostics, "a separately configured read-only provider is required")
			return 2
		}
		defer configured.close()
		provider = configured
	}
	observer, ok := provider.(pendingRestoreProvider)
	if !ok {
		fmt.Fprintln(diagnostics, "a separately configured read-only provider is required")
		return 2
	}
	owner, err := openScratchOwner(ctx, source.config)
	if err != nil {
		fmt.Fprintln(diagnostics, "restored owner database unavailable")
		return 1
	}
	defer owner.close()
	guard := pinnedRecoveryGuard{source: source, owner: pgRecoveryGuard{owner: owner, pending: pending}}
	request := mediaerasurejournal.VerifiedRecoveryRequest{Pin: source.pin, Lookup: pending.Pending.Lookup(), PendingSHA256: pending.SHA256}
	ref, err := authority.RecoverVerifiedReceipt(ctx, request, guard, pinnedRecoveryObserver{source: source, provider: observer})
	if err != nil {
		fmt.Fprintln(diagnostics, "pending recovery blocked; keep the serving gate closed")
		return 1
	}
	if err := json.NewEncoder(output).Encode(recoveryResult{Status: quarantined, SuccessorCheckpoint: ref}); err != nil {
		return 1
	}
	return 3
}

// A lost acknowledgment can leave an exact VERIFIED tail in the journal
// while the independently pinned predecessor still records PENDING. Find
// the requested latest receipt here. The authority authenticates the exact
// predecessor and admissible journal delta before calling the owner or S3.
func (source *pinnedSource) recoveryPending(ctx context.Context, sum string) (mediaerasurejournal.PendingReceipt, error) {
	if err := source.checkRecoveryPin(ctx); err != nil {
		return mediaerasurejournal.PendingReceipt{}, err
	}
	inventory, err := source.journal.Capture(ctx, source.config.maxFiles)
	if err != nil {
		return mediaerasurejournal.PendingReceipt{}, errRestoreBlocked
	}
	plan, err := projectRestorePlan(source.pin, inventory)
	if err != nil {
		return mediaerasurejournal.PendingReceipt{}, err
	}
	for _, entry := range plan.entries {
		if pending := entry.status.Pending; pending.SHA256 == sum && pending.Valid() {
			return pending, nil
		}
	}
	return mediaerasurejournal.PendingReceipt{}, errRestoreBlocked
}

func (source *pinnedSource) checkRecoveryPin(ctx context.Context) error {
	pin, err := mediaerasurejournal.ReadRestorePin(source.config.pinFile)
	if ctx.Err() != nil || err != nil || pin != source.pin {
		return errRestoreBlocked
	}
	return nil
}

type pinnedRecoveryGuard struct {
	source *pinnedSource
	owner  pgRecoveryGuard
}

func (guard pinnedRecoveryGuard) CheckRecoveryPin(ctx context.Context, pin restorePin) error {
	if pin != guard.source.pin {
		return errRestoreBlocked
	}
	return guard.source.checkRecoveryPin(ctx)
}

func (guard pinnedRecoveryGuard) WithRecoveryQuarantine(ctx context.Context, pin restorePin, inventory string, apply func(context.Context) error) error {
	if err := guard.CheckRecoveryPin(ctx, pin); err != nil {
		return err
	}
	return guard.owner.WithRecoveryQuarantine(ctx, pin, inventory, func(ctx context.Context) error {
		if guard.CheckRecoveryPin(ctx, pin) != nil || apply(ctx) != nil {
			return errRestoreBlocked
		}
		return guard.CheckRecoveryPin(ctx, pin)
	})
}

type pinnedRecoveryObserver struct {
	source   *pinnedSource
	provider pendingRestoreProvider
}

func (observer pinnedRecoveryObserver) VerifyPendingSignatureOriginalRestore(ctx context.Context, pending mediaerasurejournal.PendingReceipt) (mediaerasurejournal.Verified, error) {
	proof, err := observer.provider.VerifyPendingSignatureOriginalRestore(ctx, pending)
	if err != nil || observer.source.checkRecoveryPin(ctx) != nil {
		return mediaerasurejournal.Verified{}, errRestoreBlocked
	}
	return proof, nil
}

func loadRecoverySigner(value func(string) string, config restoreConfig) (ed25519.PrivateKey, error) {
	path := value("RECOVERY_SIGNING_SEED_FILE")
	if !absolutePath(path) {
		return nil, errRestoreBlocked
	}
	physical, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, errRestoreBlocked
	}
	for _, root := range []string{config.journalDir, config.storeDir} {
		directory, err := filepath.EvalSymlinks(root)
		if err != nil || withinPath(directory, physical) {
			return nil, errRestoreBlocked
		}
	}
	seed, err := readPrivateFile(path, ed25519.SeedSize)
	defer clear(seed)
	if err != nil || len(seed) != ed25519.SeedSize || bytes.Equal(seed, make([]byte, ed25519.SeedSize)) {
		return nil, errRestoreBlocked
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, errRestoreBlocked
	}
	for _, other := range []string{config.journalKeyFile, config.verifierFile, config.pinFile, config.databaseURLFile, value("PROVIDER_BARRIER_SEAL_FILE")} {
		if other == "" {
			continue
		}
		otherInfo, err := os.Lstat(other)
		if err != nil || os.SameFile(info, otherInfo) {
			return nil, errRestoreBlocked
		}
		if otherInfo.Size() == ed25519.SeedSize {
			data, err := readPrivateFile(other, ed25519.SeedSize)
			matches := bytes.Equal(seed, data)
			clear(data)
			if err != nil || matches {
				return nil, errRestoreBlocked
			}
		}
	}
	return ed25519.NewKeyFromSeed(seed), nil
}
