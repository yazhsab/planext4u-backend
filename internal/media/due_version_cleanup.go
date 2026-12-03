package media

import (
	"context"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// DueVersionCleaner is a cleanup-only boundary used by the explicit one-asset
// command. Its database pool must connect as the dedicated cleanup login and
// assume the NOLOGIN planext4u_media_cleanup role with SET ROLE. Its S3 client
// must use a separate version-cleanup identity. Provisioning remains outside
// the ordinary media runtime.
type DueVersionCleaner struct {
	pool   *pgxpool.Pool
	purger exactKeyVersionPurger
}

type exactKeyVersionPurger interface {
	purgeExactKey(context.Context, string) (versionPurgeSummary, error)
}

type DueVersionPurgeResult struct {
	AlreadyPurged   bool
	VersionsDeleted int
	MarkersDeleted  int
}

type DueVersionBatchResult struct {
	Selected      int
	Purged        int
	AlreadyPurged int
}

type DueVersionSweepResult struct {
	Requests      int
	Selected      int
	Purged        int
	AlreadyPurged int
	NextAfter     string
	FailedRequest string
	RepeatCurrent bool
}

// SweepDueRequests performs one bounded pass over currently due media tasks.
// Discovery grants no terminal receipt. Each request and asset is rechecked
// under its own locks; an error stops the pass and leaves remaining work for
// the next invocation.
func (cleaner *DueVersionCleaner) SweepDueRequests(ctx context.Context, maxRequests, batchLimit int, afterRequest string) (DueVersionSweepResult, error) {
	var result DueVersionSweepResult
	if cleaner == nil || cleaner.pool == nil || cleaner.purger == nil || maxRequests < 1 || maxRequests > 25 || batchLimit < 1 || batchLimit > 100 || (afterRequest != "" && !safeID(afterRequest)) {
		return result, ErrInvalidRequest
	}
	rows, err := cleaner.pool.Query(ctx, `SELECT request_id FROM identity.privacy_media_due_cleanup_requests($1,$2)`, maxRequests, afterRequest)
	if err != nil {
		return result, fmt.Errorf("discover due media cleanup requests: %w", err)
	}
	ids := make([]string, 0, maxRequests)
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return result, fmt.Errorf("read due media cleanup request: %w", err)
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return result, fmt.Errorf("finish due media cleanup discovery: %w", err)
	}
	if len(ids) > maxRequests {
		return result, fmt.Errorf("media cleanup request limit exceeded: %w", ErrDependency)
	}
	for _, id := range ids {
		batch, batchErr := cleaner.PurgeDueBatch(ctx, id, batchLimit)
		result.Requests++
		result.Selected += batch.Selected
		result.Purged += batch.Purged
		result.AlreadyPurged += batch.AlreadyPurged
		if batchErr != nil {
			result.FailedRequest = id
			return result, fmt.Errorf("clean due media request: %w", batchErr)
		}
		// A full batch may leave more assets on this request. Keep the prior
		// cursor so the next pass revisits it instead of skipping its tail.
		if batch.Selected == batchLimit {
			result.RepeatCurrent = true
			return result, nil
		}
		result.NextAfter = id
	}
	return result, nil
}

// PurgeDueBatch processes at most 100 exact assets for one explicit request.
// Discovery returns IDs only; each asset receives the complete fresh authority,
// grant, reference and object-version proof in PurgeDueAsset. On the first
// failure, the remaining assets are untouched and this batch is retryable.
func (cleaner *DueVersionCleaner) PurgeDueBatch(ctx context.Context, requestID string, limit int) (DueVersionBatchResult, error) {
	var result DueVersionBatchResult
	if cleaner == nil || cleaner.pool == nil || cleaner.purger == nil || !safeID(requestID) || limit < 1 || limit > 100 {
		return result, ErrInvalidRequest
	}
	rows, err := cleaner.pool.Query(ctx, `SELECT asset_id::text FROM media.due_version_purge_candidates($1,$2)`, requestID, limit)
	if err != nil {
		return result, fmt.Errorf("discover due media version purge candidates: %w", err)
	}
	ids := make([]string, 0, limit)
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return result, fmt.Errorf("read due media version purge candidate: %w", err)
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return result, fmt.Errorf("finish due media version purge discovery: %w", err)
	}
	if len(ids) > limit {
		return result, fmt.Errorf("media cleanup candidate limit exceeded: %w", ErrDependency)
	}
	result.Selected = len(ids)
	for _, id := range ids {
		item, purgeErr := cleaner.PurgeDueAsset(ctx, requestID, id)
		if purgeErr != nil {
			return result, fmt.Errorf("purge selected due media asset: %w", purgeErr)
		}
		if item.AlreadyPurged {
			result.AlreadyPurged++
		} else {
			result.Purged++
		}
	}
	return result, nil
}

func NewDueVersionCleaner(pool *pgxpool.Pool, client *s3.Client, bucket string) (*DueVersionCleaner, error) {
	if pool == nil || client == nil {
		return nil, ErrInvalidRequest
	}
	purger, err := newVersionPurger(client, bucket)
	if err != nil {
		return nil, err
	}
	return &DueVersionCleaner{pool: pool, purger: purger}, nil
}

// PurgeDueAsset holds a single READ COMMITTED transaction from the identity
// due-request/policy/hold lock through the media purge-state and asset locks,
// cross-service reference checks, exact-key S3 zero-version proof and durable
// evidence mark. A failed S3 operation or DB commit leaves work retryable. It
// never issues a terminal account-erasure receipt.
func (cleaner *DueVersionCleaner) PurgeDueAsset(ctx context.Context, requestID, assetID string) (DueVersionPurgeResult, error) {
	var result DueVersionPurgeResult
	if cleaner == nil || cleaner.pool == nil || cleaner.purger == nil || !safeID(requestID) || uuid.Validate(assetID) != nil {
		return result, ErrInvalidRequest
	}
	tx, err := cleaner.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return result, fmt.Errorf("begin due media version purge: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// SET ROLE alone is insufficient: a migration administrator could assume
	// the cleanup role. Require the separate session login on every attempt,
	// including idempotent readback, before any owner or S3 operation.
	var login, role string
	var canLogin, superuser, createRole, createDB, replication, bypassRLS bool
	var safeCleanupRole bool
	var otherMemberships int
	if err := tx.QueryRow(ctx, `SELECT session_user,current_user,r.rolcanlogin,r.rolsuper,
	 r.rolcreaterole,r.rolcreatedb,r.rolreplication,r.rolbypassrls,
	 (SELECT count(*) FROM pg_auth_members m JOIN pg_roles granted ON granted.oid=m.roleid
	  WHERE (m.member=r.oid AND granted.rolname<>'planext4u_media_cleanup')
	     OR m.member=(SELECT oid FROM pg_roles WHERE rolname='planext4u_media_cleanup')),
	 EXISTS (SELECT 1 FROM pg_roles c WHERE c.rolname='planext4u_media_cleanup'
	  AND NOT c.rolcanlogin AND NOT c.rolsuper AND NOT c.rolcreaterole
	  AND NOT c.rolcreatedb AND NOT c.rolreplication AND NOT c.rolbypassrls)
	 FROM pg_roles r WHERE r.rolname=session_user`).Scan(&login, &role, &canLogin,
		&superuser, &createRole, &createDB, &replication, &bypassRLS, &otherMemberships, &safeCleanupRole); err != nil {
		return result, fmt.Errorf("check media cleanup identity: %w", err)
	}
	if login != "planext4u_media_cleanup_login" || role != "planext4u_media_cleanup" ||
		!canLogin || superuser || createRole || createDB || replication || bypassRLS || otherMemberships != 0 || !safeCleanupRole {
		return result, fmt.Errorf("media cleanup requires a separate database role: %w", ErrDependency)
	}
	var key, policy string
	var alreadyPurged bool
	if err := tx.QueryRow(ctx, `SELECT object_key,policy_version,already_purged
		FROM media.prepare_due_version_purge($1,$2)`, requestID, assetID).Scan(&key, &policy, &alreadyPurged); err != nil {
		return result, fmt.Errorf("prepare due media version purge: %w", err)
	}
	if !validObjectKey(key) || policy == "" {
		return result, fmt.Errorf("due media version purge returned invalid scope: %w", ErrDependency)
	}
	if alreadyPurged {
		if err := tx.Commit(ctx); err != nil {
			return result, fmt.Errorf("commit completed media version purge: %w", err)
		}
		result.AlreadyPurged = true
		return result, nil
	}
	summary, err := cleaner.purger.purgeExactKey(ctx, key)
	if err != nil {
		return result, fmt.Errorf("purge due media object versions: %w", err)
	}
	// purgeExactKey returns successfully only after a complete exact-key
	// listing found zero versions and zero delete markers. Do not put an
	// unverified or partially successful count into the database.
	if summary.versions < 0 || summary.deleteMarkers < 0 ||
		summary.versions > versionPurgeMaxEntries || summary.deleteMarkers > versionPurgeMaxEntries {
		return result, fmt.Errorf("media version purge summary is invalid: %w", ErrDependency)
	}
	var marked bool
	if err := tx.QueryRow(ctx, `SELECT media.finish_due_version_purge($1,$2,$3,$4,$5,$6)`,
		requestID, assetID, key, policy, summary.versions, summary.deleteMarkers).Scan(&marked); err != nil {
		return result, fmt.Errorf("record due media version purge: %w", err)
	}
	if !marked {
		return result, fmt.Errorf("media version purge mark was refused: %w", ErrDependency)
	}
	if err := tx.Commit(ctx); err != nil {
		return result, fmt.Errorf("commit due media version purge: %w", err)
	}
	result.VersionsDeleted, result.MarkersDeleted = summary.versions, summary.deleteMarkers
	return result, nil
}

var _ exactKeyVersionPurger = (*versionPurger)(nil)
