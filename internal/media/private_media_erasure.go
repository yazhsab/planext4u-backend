package media

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// VersionPurger verifies that every payload version at the exact
// owner-recorded key has gone. A fenced provider can retain its authenticated
// empty barrier. It enforces the cutoff and fails closed on unknown protection.
type VersionPurger interface {
	PurgeObjectVersions(context.Context, Asset, time.Time) error
}

type PrivateMediaErasureWorker struct {
	repository   *PostgresRepository
	purger       VersionPurger
	drainSeconds int32
	authority    erasureWorkerAuthority
}

type erasureWorkerAuthority struct {
	ready, claim, authorize, finish string
}

// NewPrivateMediaErasureWorker requires a verified hard upper bound on the
// total lifetime of any PUT admitted before a presigned grant expires.
// Deployment must also isolate eligible keys from any other writers.
func NewPrivateMediaErasureWorker(repository *PostgresRepository, purger VersionPurger, uploadDrain time.Duration) (*PrivateMediaErasureWorker, error) {
	if repository == nil || purger == nil || uploadDrain < time.Second || uploadDrain > 24*time.Hour ||
		uploadDrain%time.Second != 0 {
		return nil, ErrInvalidRequest
	}
	return &PrivateMediaErasureWorker{
		repository: repository, purger: purger, drainSeconds: int32(uploadDrain / time.Second),
		authority: erasureWorkerAuthority{
			ready: "media.private_media_erasure_ready", claim: "media.claim_private_media_erasure",
			authorize: "media.authorize_private_media_erasure_job", finish: "media.finish_private_media_erasure",
		},
	}, nil
}

// NewReadyIdentityDocumentErasureWorker requires the versioned worker
// authority, which can also drain jobs created by older releases.
func NewReadyIdentityDocumentErasureWorker(repository *PostgresRepository, purger VersionPurger, uploadDrain time.Duration) (*PrivateMediaErasureWorker, error) {
	worker, err := NewPrivateMediaErasureWorker(repository, purger, uploadDrain)
	if err != nil {
		return nil, err
	}
	worker.authority.ready += "_v11"
	worker.authority.claim += "_v11"
	worker.authority.authorize += "_v11"
	worker.authority.finish += "_v11"
	return worker, nil
}

// NewUnusedDeliverySignatureErasureWorker uses only the separately approved
// signature queue. Its provider must fence the original upload namespace.
func NewUnusedDeliverySignatureErasureWorker(repository *PostgresRepository, purger VersionPurger, uploadDrain time.Duration) (*PrivateMediaErasureWorker, error) {
	worker, err := NewPrivateMediaErasureWorker(repository, purger, uploadDrain)
	if err != nil {
		return nil, err
	}
	worker.authority = erasureWorkerAuthority{
		ready: "media.unused_delivery_signature_erasure_ready", claim: "media.claim_unused_delivery_signature_erasure",
		authorize: "media.authorize_unused_delivery_signature_erasure_job", finish: "media.finish_unused_delivery_signature_erasure",
	}
	return worker, nil
}

func (worker *PrivateMediaErasureWorker) Ready(ctx context.Context) error {
	var ready bool
	err := worker.repository.pool.QueryRow(ctx, `SELECT `+worker.authority.ready+`()
		AND has_function_privilege(current_user,$1,'EXECUTE') AND has_function_privilege(current_user,$2,'EXECUTE')
		AND has_function_privilege(current_user,$3,'EXECUTE')`,
		worker.authority.claim+"(uuid,integer)",
		worker.authority.authorize+"(uuid,uuid,integer)",
		worker.authority.finish+"(uuid,uuid,integer,text)").Scan(&ready)
	if err != nil || !ready {
		return ErrDependency
	}
	return nil
}

const (
	privateMediaErasureBudget = 25 * time.Second
	privateMediaPurgeBudget   = 12 * time.Second
)

// RunOnce durably claims one asset. The second transaction retains the live
// policy and identity locks during the bounded provider operation. If the
// process loses acknowledgement, the lease expires and the exact key is
// verified again before an immutable completion can be recorded.
func (worker *PrivateMediaErasureWorker) RunOnce(ctx context.Context) (bool, error) {
	if ctx == nil {
		return false, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, privateMediaErasureBudget)
	defer cancel()
	token := uuid.NewString()
	var assetID *string
	err := worker.repository.pool.QueryRow(ctx, `SELECT `+worker.authority.claim+`($1,$2)::text`, token, worker.drainSeconds).Scan(&assetID)
	if err != nil {
		return false, ErrDependency
	}
	if assetID == nil {
		return false, nil
	}
	tx, err := worker.repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return true, ErrDependency
	}
	defer tx.Rollback(ctx)
	var tenant, country, owner string
	var version int64
	var cutoff time.Time
	err = tx.QueryRow(ctx, `SELECT tenant_id::text,country,owner_id,asset_version,cutoff
		FROM `+worker.authority.authorize+`($1,$2,$3)`, *assetID, token, worker.drainSeconds).
		Scan(&tenant, &country, &owner, &version, &cutoff)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, worker.finish(ctx, tx, *assetID, token, "BLOCKED")
	}
	if err != nil {
		return true, ErrDependency
	}
	asset, err := scanPostgresAsset(tx.QueryRow(ctx, processingAssetSelect+` WHERE id=$1 AND tenant_id=$2
		AND country=$3 AND owner_id=$4 AND version=$5 AND lifecycle_state='DELETED'`, *assetID, tenant, country, owner, version))
	if err != nil {
		return true, ErrDependency
	}
	purgeCtx, stopPurge := context.WithTimeout(ctx, privateMediaPurgeBudget)
	purgeErr := worker.purger.PurgeObjectVersions(purgeCtx, asset, cutoff)
	purgeTimedOut := purgeCtx.Err() != nil
	stopPurge()
	switch {
	case purgeErr == nil && !purgeTimedOut:
		return true, worker.finish(ctx, tx, *assetID, token, "VERIFIED")
	case errors.Is(purgeErr, ErrVersionPurgeBlocked), errors.Is(purgeErr, ErrInvalidRequest):
		return true, worker.finish(ctx, tx, *assetID, token, "BLOCKED")
	default:
		// Even after a partial provider failure, another attempt stays bound to
		// the same tombstone, key, current policy revision and owner evidence.
		_ = worker.finish(ctx, tx, *assetID, token, "RETRY")
		return true, ErrDependency
	}
}

func (worker *PrivateMediaErasureWorker) finish(ctx context.Context, tx pgx.Tx, assetID, token, outcome string) error {
	var updated bool
	err := tx.QueryRow(ctx, `SELECT `+worker.authority.finish+`($1,$2,$3,$4)`, assetID, token, worker.drainSeconds, outcome).
		Scan(&updated)
	if err != nil || !updated || tx.Commit(ctx) != nil {
		return ErrDependency
	}
	return nil
}
