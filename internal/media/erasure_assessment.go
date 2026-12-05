package media

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/erasureassessment"
)

type ErasureAssessmentScope struct {
	TenantID string `json:"tenant_id"`
	Country  string `json:"country"`
}

type ErasureAssessment struct {
	repository              *PostgresRepository
	objects                 *S3Adapter
	scopes                  map[ErasureAssessmentScope]bool
	observeVersions         bool
	observeVersionNamespace bool
	deliveryPhotos          *S3DeliveryPhotoStorage
	signatureOriginals      *S3SignatureOriginalStorage
}

type ErasureAssessmentOptions struct {
	DeliveryPhotoStorage     *S3DeliveryPhotoStorage
	SignatureOriginalStorage *S3SignatureOriginalStorage
	Scopes                   []ErasureAssessmentScope
	ObserveVersions          bool
	ObserveVersionNamespace  bool
}

func NewErasureAssessment(repository *PostgresRepository, objects *S3Adapter, options ErasureAssessmentOptions) (*ErasureAssessment, error) {
	if repository == nil || len(options.Scopes) == 0 || len(options.Scopes) > 100 {
		return nil, erasureassessment.ErrInvalid
	}
	if options.DeliveryPhotoStorage != nil && (options.DeliveryPhotoStorage.upload == nil || options.DeliveryPhotoStorage.process == nil) || options.SignatureOriginalStorage != nil && options.SignatureOriginalStorage.client == nil {
		return nil, erasureassessment.ErrInvalid
	}
	allowed := make(map[ErasureAssessmentScope]bool, len(options.Scopes))
	for _, scope := range options.Scopes {
		id, err := uuid.Parse(scope.TenantID)
		if err != nil || id == uuid.Nil || id.String() != scope.TenantID || !validCountry(scope.Country) || allowed[scope] {
			return nil, erasureassessment.ErrInvalid
		}
		allowed[scope] = true
	}
	return &ErasureAssessment{repository: repository, objects: objects, scopes: allowed, deliveryPhotos: options.DeliveryPhotoStorage, signatureOriginals: options.SignatureOriginalStorage,
		observeVersions: options.ObserveVersions, observeVersionNamespace: options.ObserveVersionNamespace}, nil
}

// Bound the database inventory before sampling keys. The sampled paths come
// from the same PostgreSQL statement snapshot as the inventory counts.
const erasureInventorySQL = `
	WITH candidates AS MATERIALIZED (
		SELECT id, lifecycle_state, COALESCE(resource_id,'')<>'' AS resource_bound
		FROM media.assets
		WHERE tenant_id=$1 AND country=$2 AND owner_id=$3 AND classification<>'PUBLIC'
		LIMIT $4
	), sample AS MATERIALIZED (
		SELECT id FROM candidates ORDER BY id LIMIT $5
	)
	SELECT statement_timestamp(), COALESCE(c.id::text,''), COALESCE(c.lifecycle_state,''),
	       COALESCE(c.resource_bound,false),
	       COALESCE(c.lifecycle_state='DELETED' AND EXISTS (
	         SELECT 1 FROM media.processing_jobs j
	         WHERE j.asset_id=c.id AND j.tenant_id=$1 AND j.country=$2 AND j.owner_id=$3 AND j.completed_at IS NULL
	       ),false),
	       COALESCE(CASE WHEN octet_length(a.object_key)<=1024 THEN a.object_key END,''),
	       COALESCE(a.checksum_sha256::text,''), COALESCE(a.processing_source_sha256::text,''),
	       COALESCE(a.visual_processing_version,''), COALESCE(a.private_processing_version,''),COALESCE(a.purpose,''),COALESCE(a.resource_id,'')
	FROM (SELECT 1) anchor LEFT JOIN candidates c ON true
	LEFT JOIN sample s ON s.id=c.id
	LEFT JOIN media.assets a ON a.id=s.id
	ORDER BY c.id`

func (a *ErasureAssessment) Ready(ctx context.Context) error {
	// The nil tenant is outside the allowed binding space. Run the exact owner
	// query so readiness checks the required table and column grants.
	result, _, err := a.inventory(ctx, erasureassessment.Scope{TenantID: uuid.Nil.String(), Jurisdiction: "ZZ"})
	if err != nil || result.Inventory.AssetRows != 0 {
		return erasureassessment.ErrUnavailable
	}
	return nil
}

func (a *ErasureAssessment) AssessMedia(ctx context.Context, scope erasureassessment.Scope) (erasureassessment.MediaResult, error) {
	if ctx == nil || !scope.Valid() || !a.scopes[ErasureAssessmentScope{TenantID: scope.TenantID, Country: scope.Jurisdiction}] {
		return erasureassessment.MediaResult{}, erasureassessment.ErrDenied
	}
	result, assets, err := a.inventory(ctx, scope)
	if err != nil {
		return erasureassessment.MediaResult{}, err
	}
	// Release the database connection before starting optional provider reads.
	budget := erasureProviderBudget
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, time.Until(deadline)-erasureReplyBudget)
	}
	providerCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	var requests sync.WaitGroup
	if a.observeVersions {
		requests.Go(func() { result.VersionStorage = a.inspectVersionObjects(providerCtx, assets) })
	}
	if a.observeVersionNamespace {
		requests.Go(func() { result.VersionNamespace = a.inspectVersionNamespaces(providerCtx, assets) })
	}
	result.Storage = a.inspectCurrentObjects(providerCtx, assets)
	requests.Wait()
	if !result.ValidFor(scope.Jurisdiction) {
		return erasureassessment.MediaResult{}, erasureassessment.ErrUnavailable
	}
	return result, nil
}

type erasureAssetSample struct {
	id, key, checksum, sourceChecksum, visualVersion, privateVersion string
}

func (s erasureAssetSample) canonicalKey(scope erasureassessment.Scope) string {
	root := objectKey(scope.TenantID, scope.SubjectID, s.id)
	if !validObjectKey(s.key) {
		return ""
	}
	switch {
	case s.key == root && s.visualVersion == "" && s.privateVersion == "":
	case s.visualVersion == VisualProcessingVersion && s.privateVersion == "" &&
		regexpSHA256.MatchString(s.checksum) && s.key == root+"/"+VisualProcessingVersion+"/"+s.checksum:
	case s.privateVersion == PrivateProcessingVersion && s.visualVersion == "" &&
		regexpSHA256.MatchString(s.sourceChecksum) && s.key == root+"/"+PrivateProcessingVersion+"/"+s.sourceChecksum:
	default:
		return ""
	}
	return s.key
}

func (a *ErasureAssessment) inventory(ctx context.Context, scope erasureassessment.Scope) (erasureassessment.MediaResult, []Asset, error) {
	const limit = erasureassessment.MediaInventoryLimit
	const sampleLimit = erasureassessment.MediaStorageLimit
	rows, err := a.repository.pool.Query(ctx, erasureInventorySQL, scope.TenantID, scope.Jurisdiction, scope.SubjectID, limit+1, sampleLimit)
	if err != nil {
		return erasureassessment.MediaResult{}, nil, erasureassessment.ErrUnavailable
	}
	defer rows.Close()
	result := erasureassessment.MediaResult{Jurisdiction: scope.Jurisdiction}
	inventory := &result.Inventory
	assets := make([]Asset, 0, sampleLimit)
	for rows.Next() {
		var sample erasureAssetSample
		var lifecycle State
		var purpose Purpose
		var resource string
		var bound, cleanup bool
		if err = rows.Scan(&result.ObservedAt, &sample.id, &lifecycle, &bound, &cleanup,
			&sample.key, &sample.checksum, &sample.sourceChecksum, &sample.visualVersion, &sample.privateVersion, &purpose, &resource); err != nil {
			return erasureassessment.MediaResult{}, nil, erasureassessment.ErrUnavailable
		}
		if sample.id == "" {
			continue
		}
		if inventory.AssetRows == limit {
			inventory.Truncated = true
			continue
		}
		switch lifecycle {
		case StatePendingUpload:
			inventory.PendingUpload++
		case StatePendingScan:
			inventory.PendingScan++
		case StateReady:
			inventory.Ready++
		case StateRejected:
			inventory.Rejected++
		case StateExpired:
			inventory.Expired++
		case StateDeleted:
			inventory.Tombstoned++
		default:
			return erasureassessment.MediaResult{}, nil, erasureassessment.ErrUnavailable
		}
		inventory.AssetRows++
		if cleanup {
			inventory.CleanupPending++
		}
		if bound {
			inventory.ResourceBound++
		}
		if len(assets) < sampleLimit {
			assets = append(assets, Asset{ID: sample.id, TenantID: scope.TenantID, Country: scope.Jurisdiction, OwnerID: scope.SubjectID, Purpose: purpose, ResourceID: resource,
				ObjectKey: sample.canonicalKey(scope), SHA256: sample.checksum, ProcessingSourceSHA256: sample.sourceChecksum,
				VisualProcessingVersion: sample.visualVersion, PrivateProcessingVersion: sample.privateVersion})
		}
	}
	if rows.Err() != nil || result.ObservedAt.IsZero() {
		return erasureassessment.MediaResult{}, nil, erasureassessment.ErrUnavailable
	}
	result.ObservedAt = result.ObservedAt.UTC()
	rows.Close()
	a.bindErasureStorage(ctx, assets)
	return result, assets, nil
}

const (
	erasureProviderBudget = 750 * time.Millisecond
	erasureReplyBudget    = 100 * time.Millisecond
)

type objectPresence uint8
type objectRetention uint8

const (
	presenceUnknown objectPresence = iota
	presencePresent
	presenceMissing
)

const (
	retentionUnknown objectRetention = iota
	retentionActive
	retentionElapsed
)

type currentObjectEvidence struct {
	presence  objectPresence
	retention objectRetention
	hold      types.ObjectLockLegalHoldStatus
}

func (a *ErasureAssessment) inspectCurrentObjects(ctx context.Context, assets []Asset) erasureassessment.MediaStorage {
	if ctx.Err() != nil {
		return erasureassessment.MediaStorage{SampledRows: len(assets), Unverified: len(assets)}
	}
	observations := make([]currentObjectEvidence, len(assets))
	var requests sync.WaitGroup
	for i, asset := range assets {
		if store := a.erasureObjectStore(asset); asset.ObjectKey != "" && store != nil {
			requests.Go(func() { observations[i] = store.inspectErasureObject(ctx, asset.ObjectKey) })
		}
	}
	requests.Wait()
	storage := erasureassessment.MediaStorage{SampledRows: len(assets)}
	for _, observation := range observations {
		switch observation.presence {
		case presenceMissing:
			storage.MissingCurrent++
		case presencePresent:
			storage.Present++
			switch observation.retention {
			case retentionActive:
				storage.ActiveRetention++
			case retentionElapsed:
				storage.ElapsedRetention++
			default:
				storage.RetentionUnverified++
			}
			switch observation.hold {
			case types.ObjectLockLegalHoldStatusOn:
				storage.LegalHoldOn++
			case types.ObjectLockLegalHoldStatusOff:
				storage.LegalHoldOff++
			default:
				storage.LegalHoldUnverified++
			}
		default:
			storage.Unverified++
		}
	}
	return storage
}

func (a *ErasureAssessment) inspectVersionObjects(ctx context.Context, assets []Asset) *erasureassessment.MediaVersionStorage {
	storage := &erasureassessment.MediaVersionStorage{}
	var observations [erasureassessment.MediaVersionStorageLimit]ObjectVersionInventory
	var requests sync.WaitGroup
	for _, asset := range assets {
		if asset.ObjectKey == "" {
			continue
		}
		i := storage.SampledRows
		storage.SampledRows++
		if store := a.erasureObjectStore(asset); store != nil && ctx.Err() == nil {
			requests.Go(func() {
				if inventory, err := store.InventoryObjectVersions(ctx, asset); err == nil {
					observations[i] = inventory
				}
			})
		}
		if storage.SampledRows == len(observations) {
			break
		}
	}
	requests.Wait()
	for _, observation := range observations[:storage.SampledRows] {
		switch observation.State {
		case VersionInventoryComplete:
			switch {
			case len(observation.Entries) == 0:
				storage.ObservedEmpty++
			case slices.ContainsFunc(observation.Entries, func(entry ObjectVersionEntry) bool { return !entry.DeleteMarker }):
				storage.WithData++
			default:
				storage.MarkersOnly++
			}
		case VersionInventoryTruncated:
			storage.Truncated++
		case VersionInventoryUnversioned:
			storage.Unversioned++
		default:
			storage.Unverified++
		}
	}
	return storage
}

func (adapter *S3Adapter) inspectErasureObject(ctx context.Context, key string) currentObjectEvidence {
	result, err := adapter.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(adapter.bucket), Key: aws.String(key),
	}, func(options *s3.Options) { options.Retryer = aws.NopRetryer{} })
	var notFound *types.NotFound
	var noSuchKey *types.NoSuchKey
	switch {
	case ctx.Err() != nil:
		return currentObjectEvidence{}
	case errors.As(err, &notFound), errors.As(err, &noSuchKey), purgeProviderCode(err) == "NotFound", purgeProviderCode(err) == "NoSuchKey":
		return currentObjectEvidence{presence: presenceMissing}
	case err != nil || result == nil:
		return currentObjectEvidence{}
	case aws.ToBool(result.DeleteMarker):
		return currentObjectEvidence{presence: presenceMissing}
	}
	observation := currentObjectEvidence{presence: presencePresent, hold: result.ObjectLockLegalHoldStatus}
	if result.ObjectLockRetainUntilDate != nil && !result.ObjectLockRetainUntilDate.IsZero() &&
		(result.ObjectLockMode == types.ObjectLockModeGovernance || result.ObjectLockMode == types.ObjectLockModeCompliance) {
		observation.retention = retentionElapsed
		if result.ObjectLockRetainUntilDate.After(adapter.clock()) {
			observation.retention = retentionActive
		}
	}
	return observation
}
