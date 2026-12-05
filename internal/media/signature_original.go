package media

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
)

// SignatureOriginalStorage serves one provisioned upload namespace. Reads
// must verify the provider's version, checksum and size before returning bytes.
type SignatureOriginalStorage interface {
	Binding() SignatureOriginalBinding
	PresignOriginal(context.Context, Asset, time.Time) (string, map[string]string, error)
	InspectOriginal(context.Context, Asset) (SignatureOriginalVersion, error)
	ReadOriginal(context.Context, Asset, SignatureOriginalVersion) ([]byte, error)
}

type SignatureOriginalScanner interface {
	ScanSignature(context.Context, []byte) (ScanResult, error)
}

type signatureOriginalRepository interface {
	signatureOriginalScopeRequired(context.Context, string, string) (bool, error)
	createSignatureOriginal(context.Context, Asset, uuid.UUID, string) error
	readSignatureOriginal(context.Context, Asset) (*signatureOriginalRecord, error)
	sealSignatureOriginal(context.Context, Asset, signatureOriginalRecord, SignatureOriginalVersion) error
	closeSignatureOriginal(context.Context, Asset, signatureOriginalRecord, State, string) error
}

type signatureOriginalRecord struct {
	namespaceID          uuid.UUID
	fingerprint, key     string
	createdAt, expiresAt time.Time
	versionID, checksum  *string
	sealedAt             *time.Time
}

type signatureOriginalService struct {
	repository  signatureOriginalRepository
	storage     SignatureOriginalStorage
	scanner     SignatureOriginalScanner
	binding     SignatureOriginalBinding
	fingerprint string
}

// SetSignatureOriginalStorage configures new uploads in one exact scope. An
// existing binding is enforced even if startup omits this configuration later.
func (service *Service) SetSignatureOriginalStorage(storage SignatureOriginalStorage, scanner SignatureOriginalScanner) error {
	repository, ok := service.repository.(signatureOriginalRepository)
	if !ok || storage == nil || scanner == nil {
		return ErrInvalidRequest
	}
	binding := storage.Binding()
	fingerprint, err := binding.Fingerprint()
	if err != nil {
		return err
	}
	service.signatureOriginal = &signatureOriginalService{repository: repository, storage: storage, scanner: scanner, binding: binding, fingerprint: fingerprint}
	return nil
}

func (service *Service) signatureOriginalForUpload(ctx context.Context, asset Asset) (*signatureOriginalService, error) {
	if original := service.signatureOriginal; original != nil && original.matchesScope(asset) {
		if !hasCanonicalSignatureScope(asset) {
			return nil, ErrInvalidRequest
		}
		return original, nil
	}
	if repository, ok := service.repository.(signatureOriginalRepository); ok {
		required, err := repository.signatureOriginalScopeRequired(ctx, asset.TenantID, asset.Country)
		if err != nil {
			return nil, err
		}
		if required {
			return nil, ErrDependency
		}
	}
	return nil, nil
}

func (original *signatureOriginalService) matchesScope(asset Asset) bool {
	return original.binding.TenantID.String() == asset.TenantID && original.binding.Country == asset.Country
}

func (original *signatureOriginalService) presign(ctx context.Context, asset Asset) (UploadGrant, error) {
	location, headers, err := original.storage.PresignOriginal(ctx, asset, asset.UploadExpiresAt)
	if err != nil {
		return UploadGrant{}, ErrDependency
	}
	if err := original.repository.createSignatureOriginal(ctx, asset, original.binding.GenerationID, original.fingerprint); err != nil {
		return UploadGrant{}, err
	}
	return UploadGrant{Asset: asset, UploadURL: location, Headers: cloneHeaders(headers), ExpiresAt: asset.UploadExpiresAt}, nil
}

func (service *Service) readSignatureOriginal(ctx context.Context, asset Asset) (*signatureOriginalRecord, error) {
	repository, ok := service.repository.(signatureOriginalRepository)
	if !ok || !hasCanonicalSignatureScope(asset) {
		return nil, nil
	}
	return repository.readSignatureOriginal(ctx, asset)
}

func hasCanonicalSignatureScope(asset Asset) bool {
	if asset.Purpose != PurposeDeliverySignature {
		return false
	}
	for _, id := range []string{asset.ID, asset.TenantID, asset.OwnerID, asset.ResourceID} {
		value, err := uuid.Parse(id)
		if err != nil || value == uuid.Nil || value.String() != id {
			return false
		}
	}
	return true
}

func (service *Service) completeSignatureOriginal(ctx context.Context, asset Asset, record signatureOriginalRecord) (Asset, error) {
	if asset.ObjectKey != record.key || !asset.CreatedAt.Equal(record.createdAt) || !asset.UploadExpiresAt.Equal(record.expiresAt) {
		return Asset{}, ErrDependency
	}
	if record.sealedAt != nil && asset.State != StateReady {
		// Another request can commit READY between the two read statements.
		return service.readCompletedSignatureOriginal(ctx, asset, "", ErrConflict)
	}
	switch asset.State {
	case StateReady:
		if !signatureReadyMatches(asset, record, "") {
			return Asset{}, ErrDependency
		}
		return asset, nil
	case StateRejected:
		return asset, nil
	case StateExpired:
		return Asset{}, ErrExpired
	case StatePendingUpload, StatePendingScan:
	default:
		return Asset{}, ErrConflict
	}
	if !service.clock().UTC().Before(asset.UploadExpiresAt) {
		return service.closeSignatureOriginal(ctx, asset, record, StateExpired, "")
	}
	original := service.signatureOriginal
	if original == nil || !original.matchesScope(asset) || original.binding.GenerationID != record.namespaceID || original.fingerprint != record.fingerprint {
		return Asset{}, ErrDependency
	}
	version, err := original.storage.InspectOriginal(ctx, asset)
	if errors.Is(err, ErrInvalidRequest) || (err == nil && !metadataMatches(asset, version.Metadata)) {
		return service.closeSignatureOriginal(ctx, asset, record, StateRejected, "UPLOAD_METADATA_MISMATCH")
	}
	if err != nil || version.VersionID == "" || version.VersionID == "null" {
		return Asset{}, ErrDependency
	}
	if asset.State == StatePendingUpload {
		asset.State, asset.Version = StatePendingScan, asset.Version+1
		if err := service.repository.Update(ctx, asset, asset.Version-1); err != nil {
			return service.readCompletedSignatureOriginal(ctx, asset, "", ErrConflict)
		}
	}
	data, err := original.storage.ReadOriginal(ctx, asset, version)
	if err != nil {
		return Asset{}, ErrDependency
	}
	result, err := original.scanner.ScanSignature(ctx, data)
	if err != nil {
		return Asset{}, ErrDependency
	}
	if !result.Clean {
		return service.closeSignatureOriginal(ctx, asset, record, StateRejected, safeReason(result.ReasonCode))
	}
	err = original.repository.sealSignatureOriginal(ctx, asset, record, version)
	return service.readCompletedSignatureOriginal(ctx, asset, version.VersionID, err)
}

func (service *Service) closeSignatureOriginal(ctx context.Context, asset Asset, record signatureOriginalRecord, state State, reason string) (Asset, error) {
	repository := service.repository.(signatureOriginalRepository)
	err := repository.closeSignatureOriginal(ctx, asset, record, state, reason)
	return service.readCompletedSignatureOriginal(ctx, asset, "", err)
}

func (service *Service) readCompletedSignatureOriginal(ctx context.Context, original Asset, expectedVersionID string, writeErr error) (Asset, error) {
	asset, err := service.repository.Get(ctx, original.TenantID, original.OwnerID, original.ID)
	if err != nil {
		return Asset{}, ErrDependency
	}
	record, err := service.readSignatureOriginal(ctx, asset)
	if err != nil || record == nil {
		return Asset{}, ErrDependency
	}
	switch asset.State {
	case StateReady:
		if !signatureReadyMatches(asset, *record, expectedVersionID) {
			return Asset{}, ErrDependency
		}
		return asset, nil
	case StateRejected:
		return asset, nil
	case StateExpired:
		return Asset{}, ErrExpired
	}
	if writeErr != nil {
		return Asset{}, writeErr
	}
	return Asset{}, ErrConflict
}

func signatureReadyMatches(asset Asset, record signatureOriginalRecord, versionID string) bool {
	return asset.Version == 3 && asset.ReadyAt != nil && record.sealedAt != nil && asset.ReadyAt.Equal(*record.sealedAt) &&
		record.versionID != nil && *record.versionID != "" && *record.versionID != "null" &&
		(versionID == "" || *record.versionID == versionID) && record.checksum != nil && *record.checksum == asset.SHA256
}
