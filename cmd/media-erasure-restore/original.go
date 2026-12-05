//go:build linux || darwin

package main

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

type originalRecoveryLease interface {
	PendingRequest(context.Context) (mediaerasurejournal.PendingRecoveryRequest, error)
	WithPendingRecoveryDatabaseAuthorization(context.Context, mediaerasurejournal.PendingRecoveryRequest, string, func(context.Context, func(context.Context) error) error) error
	WithProviderRecoveryDatabaseAuthorization(context.Context, media.SignatureOriginalRecoveryRequest, mediaerasurejournal.CheckpointRef,
		media.ReadSignatureRestoreRecoveryProtectedPending, func(context.Context, media.SignatureRestoreRecoveryDatabaseAuthorization) error) error
}

type originalRecoveryOperation struct {
	source  *pinnedSource
	lease   originalRecoveryLease
	request mediaerasurejournal.PendingRecoveryRequest
}

func openOriginalOperation(ctx context.Context, source *pinnedSource, lease originalRecoveryLease) (originalRecoveryOperation, error) {
	if err := source.checkRecoveryPin(ctx); err != nil {
		return originalRecoveryOperation{}, err
	}
	request, err := lease.PendingRequest(ctx)
	if err != nil || request.Pin != source.pin {
		return originalRecoveryOperation{}, errRestoreBlocked
	}
	return originalRecoveryOperation{source: source, lease: lease, request: request}, nil
}

type originalRecoveryDatabaseCheckKey struct{}

func (op originalRecoveryOperation) CheckRecoveryPin(ctx context.Context, pin restorePin) error {
	if ctx == nil || pin != op.request.Pin {
		return errRestoreBlocked
	}
	if check, ok := ctx.Value(originalRecoveryDatabaseCheckKey{}).(func(context.Context) error); ok {
		if check(ctx) != nil {
			return errRestoreBlocked
		}
	}
	return op.source.checkRecoveryPin(ctx)
}

func (op originalRecoveryOperation) WithPendingRecoveryAuthorization(ctx context.Context, request mediaerasurejournal.PendingRecoveryRequest,
	inventory string, apply func(context.Context) error) error {
	if request != op.request || op.CheckRecoveryPin(ctx, request.Pin) != nil {
		return errRestoreBlocked
	}
	return op.lease.WithPendingRecoveryDatabaseAuthorization(ctx, request, inventory, func(ctx context.Context, check func(context.Context) error) error {
		if check == nil {
			return errRestoreBlocked
		}
		// The journal reuses this context under its store lock before each
		// durable mutation. A disconnected owner transaction fails closed.
		ctx = context.WithValue(ctx, originalRecoveryDatabaseCheckKey{}, check)
		if err := op.CheckRecoveryPin(ctx, request.Pin); err != nil {
			return err
		}
		if err := apply(ctx); err != nil {
			return err
		}
		return op.CheckRecoveryPin(ctx, request.Pin)
	})
}

func (op originalRecoveryOperation) checkpointAuthority(key ed25519.PrivateKey) (*mediaerasurejournal.ProtectionAuthority, error) {
	return mediaerasurejournal.NewProtectionAuthority(op.source.journal, op.source.store, op.source.config.maxFiles, key)
}

func (op originalRecoveryOperation) prepare(ctx context.Context, key ed25519.PrivateKey) (mediaerasurejournal.CheckpointRef, error) {
	authority, err := op.checkpointAuthority(key)
	if err != nil {
		return mediaerasurejournal.CheckpointRef{}, err
	}
	return authority.RecoverPendingReceipt(ctx, op.request, op)
}

func (op originalRecoveryOperation) verify(ctx context.Context, key ed25519.PrivateKey, expected mediaerasurejournal.CheckpointRef,
	successor string, observer pendingRestoreProvider) (mediaerasurejournal.CheckpointRef, error) {
	authority, err := op.checkpointAuthority(key)
	if err != nil {
		return mediaerasurejournal.CheckpointRef{}, err
	}
	return authority.RecoverReservedVerifiedReceipt(ctx, op.request, expected, successor, op,
		pinnedRecoveryObserver{source: op.source, provider: observer})
}

func (op originalRecoveryOperation) resolve(ctx context.Context, request mediaerasurejournal.PendingRecoveryRequest,
	expected mediaerasurejournal.CheckpointRef) (mediaerasurejournal.PendingReceipt, mediaerasurejournal.PendingReceipt, error) {
	if request != op.request {
		return mediaerasurejournal.PendingReceipt{}, mediaerasurejournal.PendingReceipt{}, errRestoreBlocked
	}
	return op.source.store.ReadProtectedPendingRecovery(ctx, op.source.journal, op.source.config.maxFiles, request, expected, op.CheckRecoveryPin)
}

func (op originalRecoveryOperation) storageRequest(ctx context.Context, expected mediaerasurejournal.CheckpointRef) (media.SignatureOriginalRecoveryRequest, error) {
	prior, pending, err := op.resolve(ctx, op.request, expected)
	if err != nil {
		return media.SignatureOriginalRecoveryRequest{}, err
	}
	return media.SignatureOriginalRecoveryRequest{
		RestoreID: op.request.Pin.RestoreID, OriginalPendingSHA256: prior.SHA256, PendingSHA256: pending.SHA256,
	}, nil
}

type originalRecoveryResult struct {
	Status          string                             `json:"status"`
	Checkpoint      *mediaerasurejournal.CheckpointRef `json:"checkpoint,omitempty"`
	InventorySHA256 string                             `json:"inventory_sha256,omitempty"`
	ProofSHA256     string                             `json:"proof_sha256,omitempty"`
}

func runOriginalRecovery(ctx context.Context, phase string, value func(string) string, output, diagnostics io.Writer) int {
	if value("ORIGINAL_RECOVERY_ENABLED") != "true" {
		fmt.Fprintln(diagnostics, "retained-original recovery is disabled")
		return 2
	}
	config, err := loadOriginalRecoveryConfig(phase, value)
	if err != nil {
		fmt.Fprintln(diagnostics, "invalid retained-original recovery configuration")
		return 2
	}
	ctx, cancel := context.WithTimeout(ctx, 75*time.Second)
	defer cancel()
	result, err := executeOriginalRecovery(ctx, phase, config, value)
	if err != nil {
		fmt.Fprintln(diagnostics, "retained-original recovery blocked; keep the serving gate closed")
		return 1
	}
	if err := json.NewEncoder(output).Encode(result); err != nil {
		return 1
	}
	return 3
}

func executeOriginalRecovery(ctx context.Context, phase string, config originalRecoveryConfig,
	value func(string) string) (originalRecoveryResult, error) {
	var signer ed25519.PrivateKey
	if phase == "prepare-original" || phase == "verify-original" {
		var err error
		signer, err = loadRecoverySigner(value, config.source)
		if err != nil {
			return originalRecoveryResult{}, err
		}
		defer clear(signer)
	}
	source, err := openPinnedSource(ctx, config.source)
	if err != nil {
		return originalRecoveryResult{}, err
	}
	defer source.close()
	if config.successor == source.pin.RestoreID || source.pin.Checkpoint.Generation >= maxOriginalSourceGeneration {
		return originalRecoveryResult{}, errRestoreBlocked
	}
	var provider *awsRestoreProof
	if phase != "prepare-original" {
		if phase == "describe-original" {
			provider, err = configureRestoreProviderBinding(value, source.pin)
		} else {
			provider, err = configureRestoreProvider(value, source.config, source.pin)
		}
		if err != nil || provider == nil || !provider.namespace.RecoveryWritersFenced {
			return originalRecoveryResult{}, errRestoreBlocked
		}
		defer provider.close()
	}
	pool, err := openOriginalRecoveryDatabase(ctx, config)
	if err != nil {
		return originalRecoveryResult{}, err
	}
	defer pool.Close()
	owner, err := media.NewPostgresSignatureRestoreRecovery(pool, source.pin, config.inventory, config.asset, config.change, config.drain)
	if err != nil || source.checkRecoveryPin(ctx) != nil {
		return originalRecoveryResult{}, errRestoreBlocked
	}
	lease, err := owner.Claim(ctx, config.lease)
	if err != nil {
		return originalRecoveryResult{}, err
	}
	op, err := openOriginalOperation(ctx, source, lease)
	if err != nil {
		return originalRecoveryResult{}, err
	}
	expected := mediaerasurejournal.CheckpointRef{Generation: source.pin.Checkpoint.Generation + 1, SHA256: config.pendingHead}
	switch phase {
	case "prepare-original":
		ref, err := op.prepare(ctx, signer)
		return originalRecoveryResult{Status: "PENDING_PROTECTED", Checkpoint: &ref}, err
	case "describe-original":
		err := op.describeFence(ctx, config, provider, expected)
		return originalRecoveryResult{Status: "FENCE_SCOPE_WRITTEN"}, err
	case "erase-original":
		err := op.eraseOriginal(ctx, config, provider, expected)
		return originalRecoveryResult{Status: "STORAGE_OBSERVED"}, err
	case "verify-original":
		ref, err := op.verify(ctx, signer, expected, config.successor, provider)
		return originalRecoveryResult{Status: "VERIFIED_PROTECTED", Checkpoint: &ref}, err
	default:
		return originalRecoveryResult{}, errRestoreBlocked
	}
}
