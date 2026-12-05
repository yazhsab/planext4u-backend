package media

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type ProcessingJob struct {
	AssetID, TenantID, Country, OwnerID, Token string
	Attempts                                   int
}
type ProcessingQueue interface {
	QueueProcessing(context.Context, Asset) (Asset, error)
	ClaimProcessing(context.Context) (ProcessingJob, bool, error)
	FinishProcessing(context.Context, ProcessingJob, Asset, int64, bool) error
}

// ProcessingDeletionQueue records a tombstone and its eventual object-prefix
// cleanup in the same transaction. A previously issued upload grant may remain
// usable until UploadExpiresAt, so terminal cleanup cannot run before then.
type ProcessingDeletionQueue interface {
	QueueDeletion(context.Context, string, string, string) (Asset, error)
	DeletedProcessingAsset(context.Context, ProcessingJob) (Asset, bool, error)
}

func deletionDue(asset Asset, now time.Time) time.Time {
	if asset.UploadExpiresAt.After(now) {
		return asset.UploadExpiresAt
	}
	return now
}

func (repository *PostgresRepository) QueueDeletion(ctx context.Context, tenantID, ownerID, assetID string) (Asset, error) {
	if ctx == nil || uuid.Validate(assetID) != nil || uuid.Validate(tenantID) != nil || !safeID(ownerID) {
		return Asset{}, ErrInvalidRequest
	}
	tx, err := repository.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return Asset{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	current, err := scanPostgresAsset(tx.QueryRow(ctx, processingAssetSelect+` WHERE id=$1 AND tenant_id=$2 AND owner_id=$3 FOR UPDATE`, assetID, tenantID, ownerID))
	if errors.Is(err, pgx.ErrNoRows) {
		return Asset{}, ErrNotFound
	}
	if err != nil {
		return Asset{}, err
	}
	if current.Purpose == PurposeDeliverySignature {
		if err := repository.checkSignatureRestoreAdmission(ctx, tx, current.TenantID, current.Country); err != nil {
			return Asset{}, err
		}
	}
	if requiresGovernedDeletion(current) {
		return Asset{}, ErrRetained
	}
	if current.State != StateDeleted {
		current.State = StateDeleted
		current.Version++
		if _, err = tx.Exec(ctx, `UPDATE media.assets SET status='DELETED',lifecycle_state='DELETED',version=$2,updated_at=now() WHERE id=$1`, current.ID, current.Version); err != nil {
			var databaseErr *pgconn.PgError
			if errors.As(err, &databaseErr) && databaseErr.Code == "P4M01" {
				return Asset{}, ErrRetained
			}
			return Asset{}, err
		}
		if _, err = tx.Exec(ctx, `UPDATE media.upload_sessions SET completed_at=COALESCE(completed_at,now()) WHERE asset_id=$1`, current.ID); err != nil {
			return Asset{}, err
		}
	}
	// Always lock the asset before its job; retain any processing worker's live
	// lease so final cleanup cannot race that worker's remaining write window.
	var tenant, country, owner string
	var completed *time.Time
	err = tx.QueryRow(ctx, `SELECT tenant_id::text,country,owner_id,completed_at FROM media.processing_jobs WHERE asset_id=$1 FOR UPDATE`, current.ID).Scan(&tenant, &country, &owner, &completed)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return Asset{}, err
	}
	if err == nil && (tenant != current.TenantID || country != current.Country || owner != current.OwnerID) {
		return Asset{}, ErrConflict
	}
	now := time.Now().UTC()
	due := deletionDue(current, now)
	_, err = tx.Exec(ctx, `INSERT INTO media.processing_jobs(asset_id,tenant_id,country,owner_id,next_attempt_at,created_at)VALUES($1,$2,$3,$4,$5,$6) ON CONFLICT(asset_id) DO UPDATE SET next_attempt_at=CASE WHEN media.processing_jobs.completed_at IS NULL THEN GREATEST(media.processing_jobs.next_attempt_at,$5) ELSE $5 END,completed_at=NULL`, current.ID, current.TenantID, current.Country, current.OwnerID, due, now)
	if err != nil {
		return Asset{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return Asset{}, err
	}
	return current, nil
}

func (repository *PostgresRepository) DeletedProcessingAsset(ctx context.Context, job ProcessingJob) (Asset, bool, error) {
	if ctx == nil || uuid.Validate(job.AssetID) != nil || uuid.Validate(job.TenantID) != nil || !safeID(job.OwnerID) || !validCountry(job.Country) {
		return Asset{}, false, ErrInvalidRequest
	}
	current, err := scanPostgresAsset(repository.pool.QueryRow(ctx, processingAssetSelect+` WHERE id=$1 AND tenant_id=$2 AND country=$3 AND owner_id=$4`, job.AssetID, job.TenantID, job.Country, job.OwnerID))
	if errors.Is(err, pgx.ErrNoRows) {
		return Asset{}, false, ErrNotFound
	}
	if err != nil {
		return Asset{}, false, err
	}
	return current, current.State == StateDeleted, nil
}

const processingAssetSelect = `SELECT id::text,tenant_id::text,country,owner_id,object_key,purpose,content_type,size_bytes,checksum_sha256,lifecycle_state,created_at,upload_expires_at,ready_at,rejected_code,alt_text,presentation_width,presentation_height,version,COALESCE(resource_id,''),processed_at,COALESCE(visual_processing_version,''),COALESCE(duration_ms,0),COALESCE(private_processing_version,''),COALESCE(processing_source_sha256,'') FROM media.assets`

func sealedProcessingAsset(asset Asset) bool {
	return visualPurpose(asset.Purpose) && sealedVisualAsset(asset) || externalProcessingPurpose(asset.Purpose) && sealedPrivateAsset(asset)
}
func processingTerminal(state State) bool {
	return state == StateReady || state == StateRejected || state == StateExpired || state == StateDeleted
}
func processingScope(asset Asset, job ProcessingJob) bool {
	return asset.ID == job.AssetID && asset.TenantID == job.TenantID && asset.Country == job.Country && asset.OwnerID == job.OwnerID
}
func processingMutation(current, asset Asset, expectedVersion int64) bool {
	return expectedVersion > 0 && current.Version == expectedVersion && asset.Version == expectedVersion+1 && asset.ID == current.ID && asset.TenantID == current.TenantID && asset.Country == current.Country && asset.OwnerID == current.OwnerID && asset.Purpose == current.Purpose && asset.ResourceID == current.ResourceID && asset.AltText == current.AltText && asset.CreatedAt.Equal(current.CreatedAt) && asset.UploadExpiresAt.Equal(current.UploadExpiresAt) && asset.ProcessingSourceSHA256 == current.ProcessingSourceSHA256 && processingTerminal(asset.State) && (asset.State != StateReady || sealedProcessingAsset(asset))
}
func pendingProcessing(asset Asset) Asset {
	if asset.ProcessingSourceSHA256 == "" {
		asset.ProcessingSourceSHA256 = asset.SHA256
	}
	asset.State = StatePendingScan
	asset.ReadyAt = nil
	asset.ProcessedAt = nil
	asset.VisualProcessingVersion = ""
	asset.PrivateProcessingVersion = ""
	asset.RejectedCode = ""
	asset.Width = 0
	asset.Height = 0
	asset.DurationMS = 0
	asset.Version++
	return asset
}
func (repository *PostgresRepository) QueueProcessing(ctx context.Context, requested Asset) (Asset, error) {
	if ctx == nil || uuid.Validate(requested.ID) != nil || uuid.Validate(requested.TenantID) != nil || !validCountry(requested.Country) || !safeID(requested.OwnerID) {
		return Asset{}, ErrInvalidRequest
	}
	tx, err := repository.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return Asset{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	current, err := scanPostgresAsset(tx.QueryRow(ctx, processingAssetSelect+` WHERE id=$1 AND tenant_id=$2 AND country=$3 AND owner_id=$4 FOR UPDATE`, requested.ID, requested.TenantID, requested.Country, requested.OwnerID))
	if errors.Is(err, pgx.ErrNoRows) {
		return Asset{}, ErrNotFound
	}
	if err != nil {
		return Asset{}, err
	}
	if !processingPurpose(current.Purpose) {
		return Asset{}, ErrInvalidRequest
	}
	if current.State == StateReady && sealedProcessingAsset(current) {
		return current, tx.Commit(ctx)
	}
	if current.State != StatePendingUpload && current.State != StatePendingScan && current.State != StateReady {
		return Asset{}, ErrConflict
	}
	var jobTenant, jobCountry, jobOwner string
	var completed *time.Time
	err = tx.QueryRow(ctx, `SELECT tenant_id::text,country,owner_id,completed_at FROM media.processing_jobs WHERE asset_id=$1 FOR UPDATE`, current.ID).Scan(&jobTenant, &jobCountry, &jobOwner, &completed)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return Asset{}, err
	}
	if err == nil {
		if jobTenant != current.TenantID || jobCountry != current.Country || jobOwner != current.OwnerID {
			return Asset{}, ErrConflict
		}
		if current.State == StatePendingScan && completed == nil {
			return current, tx.Commit(ctx)
		}
	}
	current = pendingProcessing(current)
	_, err = tx.Exec(ctx, `UPDATE media.assets SET lifecycle_state='PENDING_SCAN',status=$2,version=$3,ready_at=NULL,processed_at=NULL,visual_processing_version=NULL,private_processing_version=NULL,presentation_width=NULL,presentation_height=NULL,duration_ms=NULL,rejected_code=NULL,processing_source_sha256=$4,updated_at=now() WHERE id=$1`, current.ID, legacyStatus(current.State), current.Version, current.ProcessingSourceSHA256)
	if err != nil {
		return Asset{}, err
	}
	now := time.Now().UTC()
	_, err = tx.Exec(ctx, `INSERT INTO media.processing_jobs(asset_id,tenant_id,country,owner_id,next_attempt_at,created_at)VALUES($1,$2,$3,$4,$5,$5) ON CONFLICT(asset_id) DO UPDATE SET next_attempt_at=$5,lease_token=NULL,lease_until=NULL,completed_at=NULL`, current.ID, current.TenantID, current.Country, current.OwnerID, now)
	if err != nil {
		return Asset{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return Asset{}, err
	}
	return current, nil
}
func (repository *PostgresRepository) ClaimProcessing(ctx context.Context) (ProcessingJob, bool, error) {
	if ctx == nil {
		return ProcessingJob{}, false, ErrInvalidRequest
	}
	now, token := time.Now().UTC(), uuid.NewString()
	var job ProcessingJob
	err := repository.pool.QueryRow(ctx, `WITH due AS (
		SELECT j.asset_id FROM media.processing_jobs j
		WHERE j.completed_at IS NULL AND j.next_attempt_at<=$1 AND (j.lease_until IS NULL OR j.lease_until<=$1)
		AND NOT EXISTS (SELECT 1 FROM media.assets a WHERE a.id=j.asset_id
		                AND a.purpose IN ('DELIVERY_SIGNATURE','DELIVERY_PHOTO','IDENTITY_DOCUMENT')
		                AND (a.status='READY' OR a.lifecycle_state='READY' OR a.ready_at IS NOT NULL
					OR (a.purpose='DELIVERY_PHOTO' AND (a.processed_at IS NOT NULL OR a.private_processing_version IS NOT NULL))))
        AND NOT EXISTS(SELECT 1 FROM media.assets a WHERE a.id=j.asset_id AND a.purpose='DELIVERY_PHOTO' AND a.country='IN'
            AND NOT media.bound_delivery_photo_restore_scope_available(a.tenant_id,a.country))
		ORDER BY j.next_attempt_at,j.created_at,j.asset_id LIMIT 1 FOR UPDATE SKIP LOCKED
	)
	UPDATE media.processing_jobs j SET attempts=attempts+1,lease_token=$2,lease_until=$3
	FROM due WHERE j.asset_id=due.asset_id RETURNING j.asset_id::text,j.tenant_id::text,j.country,j.owner_id,j.attempts`, now, token, now.Add(2*time.Minute)).Scan(&job.AssetID, &job.TenantID, &job.Country, &job.OwnerID, &job.Attempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return ProcessingJob{}, false, nil
	}
	job.Token = token
	return job, err == nil, err
}
func (repository *PostgresRepository) FinishProcessing(ctx context.Context, job ProcessingJob, asset Asset, expectedVersion int64, complete bool) error {
	if ctx == nil || uuid.Validate(job.AssetID) != nil || uuid.Validate(job.TenantID) != nil || uuid.Validate(job.Token) != nil || !safeID(job.OwnerID) || !validCountry(job.Country) || job.Attempts < 1 {
		return ErrInvalidRequest
	}
	tx, err := repository.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	current, err := scanPostgresAsset(tx.QueryRow(ctx, processingAssetSelect+` WHERE id=$1 AND tenant_id=$2 AND country=$3 AND owner_id=$4 FOR UPDATE`, job.AssetID, job.TenantID, job.Country, job.OwnerID))
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	var leaseToken *string
	var leaseUntil, completed *time.Time
	var tenant, country, owner string
	err = tx.QueryRow(ctx, `SELECT tenant_id::text,country,owner_id,lease_token::text,lease_until,completed_at FROM media.processing_jobs WHERE asset_id=$1 FOR UPDATE`, job.AssetID).Scan(&tenant, &country, &owner, &leaseToken, &leaseUntil, &completed)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrConflict
	}
	if err != nil {
		return err
	}
	if tenant != job.TenantID || country != job.Country || owner != job.OwnerID || completed != nil || leaseToken == nil || *leaseToken != job.Token || leaseUntil == nil || !leaseUntil.After(now) {
		return ErrConflict
	}
	if complete {
		if current.State == StateDeleted && current.UploadExpiresAt.After(now) {
			return ErrConflict
		}
		if expectedVersion == 0 {
			if !processingTerminal(current.State) {
				return ErrConflict
			}
		} else {
			if !processingMutation(current, asset, expectedVersion) || !validPersistentAsset(asset) {
				return ErrConflict
			}
			var result pgconn.CommandTag
			result, err = tx.Exec(ctx, `UPDATE media.assets SET status=$2,lifecycle_state=$3,ready_at=$4,rejected_code=$5,version=$6,updated_at=now(),content_type=$7,size_bytes=$8,checksum_sha256=$9,processed_at=$10,object_key=$11,presentation_width=$12,presentation_height=$13,visual_processing_version=$14,duration_ms=$15,private_processing_version=$16,processing_source_sha256=$17 WHERE id=$1 AND version=$18`, asset.ID, legacyStatus(asset.State), asset.State, asset.ReadyAt, nullableString(asset.RejectedCode), asset.Version, asset.ContentType, asset.SizeBytes, asset.SHA256, asset.ProcessedAt, asset.ObjectKey, nullableInt(asset.Width), nullableInt(asset.Height), nullableString(asset.VisualProcessingVersion), nullableInt64(asset.DurationMS), nullableString(asset.PrivateProcessingVersion), nullableString(asset.ProcessingSourceSHA256), expectedVersion)
			if err != nil {
				return err
			}
			if result.RowsAffected() != 1 {
				return ErrConflict
			}
			if _, err = tx.Exec(ctx, `UPDATE media.upload_sessions SET completed_at=COALESCE(completed_at,$2,now()) WHERE asset_id=$1`, asset.ID, asset.ReadyAt); err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx, `UPDATE media.processing_jobs SET completed_at=$2,lease_token=NULL,lease_until=NULL WHERE asset_id=$1`, job.AssetID, now)
	} else {
		next := now.Add(time.Second * time.Duration(1<<min(job.Attempts, 8)))
		if current.State == StateDeleted && current.UploadExpiresAt.After(next) {
			next = current.UploadExpiresAt
		}
		_, err = tx.Exec(ctx, `UPDATE media.processing_jobs SET next_attempt_at=$2,lease_token=NULL,lease_until=NULL WHERE asset_id=$1`, job.AssetID, next)
	}
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

type memoryProcessingJob struct {
	job             ProcessingJob
	due, leaseUntil time.Time
	complete        bool
}

func (repository *MemoryRepository) QueueDeletion(ctx context.Context, tenantID, ownerID, assetID string) (Asset, error) {
	if ctx == nil {
		return Asset{}, ErrInvalidRequest
	}
	if err := ctx.Err(); err != nil {
		return Asset{}, err
	}
	repository.mu.Lock()
	defer repository.mu.Unlock()
	current, ok := repository.assets[assetID]
	if !ok || current.TenantID != tenantID || current.OwnerID != ownerID {
		return Asset{}, ErrNotFound
	}
	if requiresGovernedDeletion(current) {
		return Asset{}, ErrRetained
	}
	if record, ok := repository.processing[assetID]; ok && !processingScope(current, record.job) {
		return Asset{}, ErrConflict
	}
	if current.State != StateDeleted {
		current.State = StateDeleted
		current.Version++
		repository.assets[assetID] = cloneAsset(current)
	}
	if repository.processing == nil {
		repository.processing = map[string]memoryProcessingJob{}
	}
	due := deletionDue(current, time.Now().UTC())
	if record, ok := repository.processing[assetID]; ok {
		if record.complete || due.After(record.due) {
			record.due = due
		}
		record.complete = false
		repository.processing[assetID] = record
	} else {
		repository.processing[assetID] = memoryProcessingJob{job: ProcessingJob{AssetID: current.ID, TenantID: current.TenantID, Country: current.Country, OwnerID: current.OwnerID}, due: due}
	}
	return cloneAsset(current), nil
}

func (repository *MemoryRepository) DeletedProcessingAsset(ctx context.Context, job ProcessingJob) (Asset, bool, error) {
	if ctx == nil {
		return Asset{}, false, ErrInvalidRequest
	}
	if err := ctx.Err(); err != nil {
		return Asset{}, false, err
	}
	repository.mu.Lock()
	defer repository.mu.Unlock()
	current, ok := repository.assets[job.AssetID]
	if !ok || !processingScope(current, job) {
		return Asset{}, false, ErrNotFound
	}
	return cloneAsset(current), current.State == StateDeleted, nil
}

func (repository *MemoryRepository) QueueProcessing(ctx context.Context, requested Asset) (Asset, error) {
	if ctx == nil {
		return Asset{}, ErrInvalidRequest
	}
	if err := ctx.Err(); err != nil {
		return Asset{}, err
	}
	repository.mu.Lock()
	defer repository.mu.Unlock()
	current, ok := repository.assets[requested.ID]
	if !ok || current.TenantID != requested.TenantID || current.Country != requested.Country || current.OwnerID != requested.OwnerID {
		return Asset{}, ErrNotFound
	}
	if !processingPurpose(current.Purpose) {
		return Asset{}, ErrInvalidRequest
	}
	if current.State == StateReady && sealedProcessingAsset(current) {
		return cloneAsset(current), nil
	}
	if current.State != StatePendingUpload && current.State != StatePendingScan && current.State != StateReady {
		return Asset{}, ErrConflict
	}
	if repository.processing == nil {
		repository.processing = map[string]memoryProcessingJob{}
	}
	if record, ok := repository.processing[current.ID]; ok && !record.complete && current.State == StatePendingScan {
		return cloneAsset(current), nil
	}
	current = pendingProcessing(current)
	repository.assets[current.ID] = cloneAsset(current)
	repository.processing[current.ID] = memoryProcessingJob{job: ProcessingJob{AssetID: current.ID, TenantID: current.TenantID, Country: current.Country, OwnerID: current.OwnerID}, due: time.Now().UTC()}
	return cloneAsset(current), nil
}
func (repository *MemoryRepository) ClaimProcessing(ctx context.Context) (ProcessingJob, bool, error) {
	if ctx == nil {
		return ProcessingJob{}, false, ErrInvalidRequest
	}
	if err := ctx.Err(); err != nil {
		return ProcessingJob{}, false, err
	}
	repository.mu.Lock()
	defer repository.mu.Unlock()
	now := time.Now().UTC()
	var chosen string
	var at time.Time
	for id, record := range repository.processing {
		if record.complete || record.due.After(now) || record.leaseUntil.After(now) || requiresGovernedDeletion(repository.assets[id]) {
			continue
		}
		if chosen == "" || record.due.Before(at) || record.due.Equal(at) && id < chosen {
			chosen = id
			at = record.due
		}
	}
	if chosen == "" {
		return ProcessingJob{}, false, nil
	}
	record := repository.processing[chosen]
	record.job.Token = uuid.NewString()
	record.job.Attempts++
	record.leaseUntil = now.Add(2 * time.Minute)
	repository.processing[chosen] = record
	return record.job, true, nil
}
func (repository *MemoryRepository) FinishProcessing(ctx context.Context, job ProcessingJob, asset Asset, expectedVersion int64, complete bool) error {
	if ctx == nil || job.Attempts < 1 || job.Token == "" {
		return ErrInvalidRequest
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	repository.mu.Lock()
	defer repository.mu.Unlock()
	current, ok := repository.assets[job.AssetID]
	if !ok || !processingScope(current, job) {
		return ErrNotFound
	}
	record, ok := repository.processing[job.AssetID]
	now := time.Now().UTC()
	if !ok || record.complete || record.job.Token != job.Token || !record.leaseUntil.After(now) || !processingScope(current, record.job) {
		return ErrConflict
	}
	if complete {
		if current.State == StateDeleted && current.UploadExpiresAt.After(now) {
			return ErrConflict
		}
		if expectedVersion == 0 {
			if !processingTerminal(current.State) {
				return ErrConflict
			}
		} else {
			if !processingMutation(current, asset, expectedVersion) || !validMetadata(ObjectMetadata{ContentType: asset.ContentType, SizeBytes: asset.SizeBytes, SHA256: asset.SHA256}, asset.Purpose) || asset.State == StateRejected && asset.RejectedCode == "" {
				return ErrConflict
			}
			repository.assets[job.AssetID] = cloneAsset(asset)
		}
		record.complete = true
	} else {
		record.due = now.Add(time.Second * time.Duration(1<<min(job.Attempts, 8)))
		if current.State == StateDeleted && current.UploadExpiresAt.After(record.due) {
			record.due = current.UploadExpiresAt
		}
	}
	record.job.Token = ""
	record.leaseUntil = time.Time{}
	repository.processing[job.AssetID] = record
	return nil
}
