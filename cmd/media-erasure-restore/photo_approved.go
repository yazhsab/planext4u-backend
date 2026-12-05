//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

const approvedPhotoRecoveryRole = "planext4u_media_bound_photo_restore_recovery_runtime"

type approvedPhotoRecoveryLease interface {
	PendingRequest(context.Context) (mediaerasurejournal.PhotoPendingRecoveryRequest, error)
	WithPhotoPendingRecoveryDatabaseAuthorization(context.Context, mediaerasurejournal.PhotoPendingRecoveryRequest, string, func(context.Context, func(context.Context) error) error) error
	WithPhotoProviderRecoveryDatabaseAuthorization(context.Context, media.PhotoBundleRecoveryRequest, mediaerasurejournal.CheckpointRef,
		media.ReadPhotoRestoreRecoveryProtectedPending, func(context.Context, media.PhotoRestoreRecoveryDatabaseAuthorization) error) error
}

type approvedPhotoStorage interface {
	RecoverPhotoBundle(context.Context, media.PhotoBundleRecoveryRequest) (string, error)
	RecoverHistoricalPhotoBundle(context.Context, media.PhotoBundleRecoveryRequest) (string, error)
}

type approvedPhotoInventoryReader interface {
	InspectPhotoBundleRecovery(context.Context, media.PhotoBundleRecoveryRequest, media.PhotoBundleRecoveryAuthority) (media.PhotoRecoveryInventory, error)
}

type approvedPhotoDependencies struct {
	claim           func(context.Context, originalRecoveryConfig, *photoPinnedSource) (approvedPhotoRecoveryLease, func(), error)
	loadAWS         func(context.Context, media.DeliveryPhotoStorageBinding) (aws.Config, error)
	broker          func(context.Context, aws.Config, media.S3PhotoBundleRecoveryConfig, string, []byte, media.PhotoBundleRecoveryAuthority) (approvedPhotoStorage, error)
	verifier        func(context.Context, aws.Config, media.S3PhotoBundleRecoveryConfig, string, []byte) (mediaerasurejournal.PhotoRecoveryProviderObserver, error)
	inventoryReader func(context.Context, aws.Config, media.S3PhotoBundleRecoveryConfig, string, []byte) (approvedPhotoInventoryReader, error)
}

var approvedPhotoProduction = approvedPhotoDependencies{claim: claimApprovedPhotoRecovery, loadAWS: loadApprovedPhotoAWS,
	broker: func(ctx context.Context, base aws.Config, cfg media.S3PhotoBundleRecoveryConfig, read string, seal []byte, authority media.PhotoBundleRecoveryAuthority) (approvedPhotoStorage, error) {
		return media.NewS3PhotoBundleRecoveryBroker(ctx, base, cfg, read, seal, authority, time.Now)
	},
	verifier: func(ctx context.Context, base aws.Config, cfg media.S3PhotoBundleRecoveryConfig, read string, seal []byte) (mediaerasurejournal.PhotoRecoveryProviderObserver, error) {
		return media.NewS3PhotoBundleRecoveryVerifier(ctx, base, cfg, read, seal, time.Now)
	},
	inventoryReader: func(ctx context.Context, base aws.Config, cfg media.S3PhotoBundleRecoveryConfig, read string, seal []byte) (approvedPhotoInventoryReader, error) {
		return media.NewS3PhotoBundleRecoveryVerifier(ctx, base, cfg, read, seal, time.Now)
	},
}

// Reuse only the common private-file/lease parser. Photo identity, the dedicated
// runtime role, receipt cohort and provider profile are checked independently.
func loadApprovedPhotoConfig(phase string, value func(string) string) (originalRecoveryConfig, error) {
	legacyPhase, ok := map[string]string{"prepare-photo-recovery": "prepare-original", "describe-photo-recovery": "describe-original",
		"inspect-photo-recovery": "erase-original", "erase-photo-recovery": "erase-original", "erase-history-photo-recovery": "erase-original", "verify-photo-recovery": "verify-original"}[phase]
	if !ok {
		return originalRecoveryConfig{}, errRestoreBlocked
	}
	cfg, err := loadOriginalRecoveryConfig(legacyPhase, photoRecoverySignerValues(value))
	if err != nil || cfg.login == approvedPhotoRecoveryRole || cfg.login == "planext4u_media_owner" {
		return originalRecoveryConfig{}, errRestoreBlocked
	}
	if phase == "inspect-photo-recovery" {
		cfg.scopeFile = value("PROVIDER_VERSION_INVENTORY_FILE")
		if !originalRecoveryOutputPath(cfg.source, cfg.scopeFile) {
			return originalRecoveryConfig{}, errRestoreBlocked
		}
	}
	if phase == "erase-history-photo-recovery" {
		history := photoHistoryConfig(value)
		if err := checkPhotoHistoryFiles(cfg, value("BARRIER_SEAL_FILE"), history); err != nil {
			return originalRecoveryConfig{}, err
		}
	}
	return cfg, nil
}

func photoRecoverySignerValues(value func(string) string) func(string) string {
	return func(name string) string {
		if name == "PROVIDER_BARRIER_SEAL_FILE" {
			return value("BARRIER_SEAL_FILE")
		}
		return value(name)
	}
}

func runApprovedPhotoRecovery(ctx context.Context, phase string, value func(string) string, output, diagnostic io.Writer, deps approvedPhotoDependencies) int {
	if value("PHOTO_RECOVERY_ENABLED") != "true" {
		fmt.Fprintln(diagnostic, "fresh photo recovery is disabled")
		return 2
	}
	if phase == "erase-history-photo-recovery" && value("HISTORICAL_RECOVERY_ENABLED") != "true" {
		fmt.Fprintln(diagnostic, "historical photo recovery is disabled")
		return 2
	}
	cfg, err := loadApprovedPhotoConfig(phase, value)
	if err != nil {
		fmt.Fprintln(diagnostic, "invalid fresh photo recovery configuration")
		return 2
	}
	ctx, cancel := context.WithTimeout(ctx, 75*time.Second)
	defer cancel()
	result, err := executeApprovedPhotoRecovery(ctx, phase, cfg, value, deps)
	if err != nil {
		fmt.Fprintln(diagnostic, "fresh photo recovery blocked; keep the serving gate closed")
		return 1
	}
	if json.NewEncoder(output).Encode(result) != nil {
		return 1
	}
	return 3 // Every phase retains quarantine; only separate adoption can admit serving.
}

func executeApprovedPhotoRecovery(ctx context.Context, phase string, cfg originalRecoveryConfig, value func(string) string, deps approvedPhotoDependencies) (originalRecoveryResult, error) {
	if deps.claim == nil {
		return originalRecoveryResult{}, errRestoreBlocked
	}
	source, err := openPhotoPinnedSource(ctx, cfg.source)
	if err != nil {
		return originalRecoveryResult{}, err
	}
	defer source.close()
	if source.pin.Checkpoint.Generation >= maxOriginalSourceGeneration || cfg.successor == source.pin.RestoreID {
		return originalRecoveryResult{}, errRestoreBlocked
	}
	var signer ed25519.PrivateKey
	if phase == "prepare-photo-recovery" || phase == "verify-photo-recovery" {
		signer, err = loadRecoverySigner(photoRecoverySignerValues(value), source.config)
		if err != nil {
			return originalRecoveryResult{}, err
		}
		defer clear(signer)
	}
	var provider *approvedPhotoProvider
	if phase != "prepare-photo-recovery" {
		provider, err = loadApprovedPhotoProvider(phase, value, source, deps)
		if err != nil {
			return originalRecoveryResult{}, err
		}
		defer provider.close()
	}
	lease, closeLease, err := deps.claim(ctx, cfg, source)
	if err != nil || lease == nil || closeLease == nil {
		return originalRecoveryResult{}, errRestoreBlocked
	}
	defer closeLease()
	request, err := lease.PendingRequest(ctx)
	if err != nil || !request.Valid() || request.Pin != source.pin || request.Candidate.ApprovalChangeID != cfg.change || request.Candidate.Anchor.Scope.AssetID != cfg.asset.String() {
		return originalRecoveryResult{}, errRestoreBlocked
	}
	op := approvedPhotoOperation{source: source, lease: lease, request: request}
	op.checkSecrets = func(ctx context.Context) error {
		if err := source.check(ctx); err != nil {
			return err
		}
		if len(signer) != 0 {
			current, err := loadRecoverySigner(photoRecoverySignerValues(value), source.config)
			defer clear(current)
			if err != nil || !bytes.Equal(current, signer) {
				return errRestoreBlocked
			}
		}
		if provider != nil {
			return provider.checkSecret()
		}
		return nil
	}
	if err := op.CheckPhotoRecoveryPin(ctx, source.pin); err != nil {
		return originalRecoveryResult{}, err
	}
	expected := mediaerasurejournal.CheckpointRef{Generation: source.pin.Checkpoint.Generation + 1, SHA256: cfg.pendingHead}
	switch phase {
	case "prepare-photo-recovery", "verify-photo-recovery":
		authority, err := mediaerasurejournal.NewProtectionAuthority(source.journal, source.store, source.config.maxFiles, signer)
		if err != nil {
			return originalRecoveryResult{}, err
		}
		if phase == "prepare-photo-recovery" {
			ref, err := authority.RecoverPhotoPendingReceipt(ctx, request, op)
			return originalRecoveryResult{Status: "PENDING_PROTECTED", Checkpoint: &ref}, err
		}
		observer := &approvedPhotoObserver{operation: op, provider: provider}
		ref, err := authority.RecoverPhotoReservedVerifiedReceipt(ctx, request, expected, cfg.successor, op, observer)
		return originalRecoveryResult{Status: "VERIFIED_PROTECTED", Checkpoint: &ref}, err
	case "describe-photo-recovery", "inspect-photo-recovery", "erase-photo-recovery", "erase-history-photo-recovery":
		return op.providerPhase(ctx, phase, cfg, provider, expected)
	default:
		return originalRecoveryResult{}, errRestoreBlocked
	}
}

type approvedPhotoDatabaseCheckKey struct{}
type approvedPhotoOperation struct {
	source       *photoPinnedSource
	lease        approvedPhotoRecoveryLease
	request      mediaerasurejournal.PhotoPendingRecoveryRequest
	checkSecrets func(context.Context) error
}

func (op approvedPhotoOperation) CheckPhotoRecoveryPin(ctx context.Context, pin mediaerasurejournal.RestorePin) error {
	if ctx == nil || pin != op.request.Pin || op.checkSecrets == nil || op.checkSecrets(ctx) != nil {
		return errRestoreBlocked
	}
	if check, ok := ctx.Value(approvedPhotoDatabaseCheckKey{}).(func(context.Context) error); ok && check(ctx) != nil {
		return errRestoreBlocked
	}
	return ctx.Err()
}

func (op approvedPhotoOperation) WithPhotoPendingRecoveryAuthorization(ctx context.Context, request mediaerasurejournal.PhotoPendingRecoveryRequest, inventory string, apply func(context.Context) error) error {
	if request != op.request || op.lease == nil || apply == nil || op.CheckPhotoRecoveryPin(ctx, request.Pin) != nil {
		return errRestoreBlocked
	}
	return op.lease.WithPhotoPendingRecoveryDatabaseAuthorization(ctx, request, inventory, func(held context.Context, check func(context.Context) error) error {
		if check == nil {
			return errRestoreBlocked
		}
		held = context.WithValue(held, approvedPhotoDatabaseCheckKey{}, check)
		if op.CheckPhotoRecoveryPin(held, request.Pin) != nil || apply(held) != nil {
			return errRestoreBlocked
		}
		return op.CheckPhotoRecoveryPin(held, request.Pin)
	})
}

func (op approvedPhotoOperation) resolve(ctx context.Context, request mediaerasurejournal.PhotoPendingRecoveryRequest, expected mediaerasurejournal.CheckpointRef) (mediaerasurejournal.PendingReceipt, mediaerasurejournal.PendingReceipt, error) {
	if request != op.request || op.CheckPhotoRecoveryPin(ctx, request.Pin) != nil {
		return mediaerasurejournal.PendingReceipt{}, mediaerasurejournal.PendingReceipt{}, errRestoreBlocked
	}
	return op.source.store.ReadProtectedPhotoPendingRecovery(ctx, op.source.journal, op.source.config.maxFiles, request, expected, op.CheckPhotoRecoveryPin)
}

func claimApprovedPhotoRecovery(ctx context.Context, cfg originalRecoveryConfig, source *photoPinnedSource) (approvedPhotoRecoveryLease, func(), error) {
	dsn, err := readPrivateFile(cfg.source.databaseURLFile, 4096)
	if err != nil {
		return nil, nil, errRestoreBlocked
	}
	defer clear(dsn)
	settings, err := originalRecoveryDatabaseConfig(strings.TrimSpace(string(dsn)), cfg)
	if err != nil {
		return nil, nil, err
	}
	settings.ConnConfig.RuntimeParams["application_name"] = "media-photo-approved-recovery"
	settings.AfterConnect = func(ctx context.Context, connection *pgx.Conn) error {
		var valid bool
		if err := connection.QueryRow(ctx, `SELECT session_user::text=$1 AND current_user::text=$1 AND current_database()::text=$2`, cfg.login, cfg.source.databaseName).Scan(&valid); err != nil || !valid {
			return errRestoreBlocked
		}
		_, err := connection.Exec(ctx, `SET ROLE planext4u_media_bound_photo_restore_recovery_runtime`)
		return err
	}
	pool, err := pgxpool.NewWithConfig(ctx, settings)
	if err != nil {
		return nil, nil, errRestoreBlocked
	}
	owner, err := media.NewPostgresPhotoRestoreRecovery(pool, source.pin, cfg.inventory, cfg.asset, cfg.change, cfg.drain)
	if err != nil {
		pool.Close()
		return nil, nil, err
	}
	lease, err := owner.Claim(ctx, cfg.lease)
	if err != nil {
		pool.Close()
		return nil, nil, err
	}
	return lease, pool.Close, nil
}
