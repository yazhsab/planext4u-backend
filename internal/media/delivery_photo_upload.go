package media

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
)

type deliveryPhotoRecord struct {
	namespace                                                    uuid.UUID
	fingerprint, key, kind, checksum                             string
	size                                                         int64
	created, expires                                             time.Time
	original, derived, derivedSHA, derivedKind, terminal, reason *string
	derivedSize                                                  *int64
	queued, sealed, closed                                       *time.Time
}

type deliveryPhotoRepository interface {
	deliveryPhotoScopeRequired(context.Context, string, string) (bool, error)
	createDeliveryPhoto(context.Context, Asset, DeliveryPhotoStorageBinding) error
	readDeliveryPhoto(context.Context, Asset) (*deliveryPhotoRecord, error)
	queueDeliveryPhoto(context.Context, Asset, deliveryPhotoRecord, DeliveryPhotoVersion) error
	finishDeliveryPhoto(context.Context, Asset, deliveryPhotoRecord, ProcessingJob, DeliveryPhotoVersion) error
	closeDeliveryPhoto(context.Context, Asset, deliveryPhotoRecord, *ProcessingJob, State, string) error
}

type deliveryPhotoService struct {
	repository  deliveryPhotoRepository
	storage     DeliveryPhotoStorage
	scanner     DeliveryPhotoScanner
	processor   DeliveryPhotoProcessor
	binding     DeliveryPhotoStorageBinding
	fingerprint string
}

func (s *Service) SetDeliveryPhotoStorage(storage DeliveryPhotoStorage, scanner DeliveryPhotoScanner, processor DeliveryPhotoProcessor) error {
	repo, ok := s.repository.(deliveryPhotoRepository)
	if !ok || storage == nil || scanner == nil || processor == nil {
		return ErrInvalidRequest
	}
	b := storage.Binding()
	fingerprint, err := b.Fingerprint()
	if err != nil {
		return err
	}
	s.deliveryPhoto = &deliveryPhotoService{repository: repo, storage: storage, scanner: scanner, processor: processor, binding: b, fingerprint: fingerprint}
	return nil
}

func canonicalDeliveryPhoto(a Asset) bool {
	return a.Country == "IN" && a.Purpose == PurposeDeliveryPhoto && canonicalSignatureUUID(a.ID) && canonicalSignatureUUID(a.TenantID) && canonicalSignatureUUID(a.OwnerID) && canonicalSignatureUUID(a.ResourceID)
}

func (p *deliveryPhotoService) matches(a Asset) bool {
	return p != nil && p.binding.TenantID.String() == a.TenantID && p.binding.Country == a.Country
}

func (s *Service) presignDeliveryPhoto(ctx context.Context, a Asset) (UploadGrant, bool, error) {
	if a.Purpose != PurposeDeliveryPhoto || a.Country != "IN" {
		return UploadGrant{}, false, nil
	}
	if err := s.authorizeSignatureRestoreScope(ctx, a); err != nil {
		return UploadGrant{}, true, err
	}
	p := s.deliveryPhoto
	if p.matches(a) {
		if !canonicalDeliveryPhoto(a) || a.AltText != "" || a.Width != 0 || a.Height != 0 {
			return UploadGrant{}, true, ErrInvalidRequest
		}
		location, headers, err := p.storage.PresignPhoto(ctx, a)
		if err != nil {
			return UploadGrant{}, true, ErrDependency
		}
		if err := p.repository.createDeliveryPhoto(ctx, a, p.binding); err != nil {
			return UploadGrant{}, true, err
		}
		return UploadGrant{Asset: a, UploadURL: location, Headers: cloneHeaders(headers), ExpiresAt: a.UploadExpiresAt}, true, nil
	}
	if repo, ok := s.repository.(deliveryPhotoRepository); ok {
		required, err := repo.deliveryPhotoScopeRequired(ctx, a.TenantID, a.Country)
		if err != nil {
			return UploadGrant{}, true, err
		}
		if required {
			return UploadGrant{}, true, ErrDependency
		}
	}
	return UploadGrant{}, false, nil
}

func (s *Service) readDeliveryPhoto(ctx context.Context, a Asset) (*deliveryPhotoRecord, error) {
	if repo, ok := s.repository.(deliveryPhotoRepository); ok && canonicalDeliveryPhoto(a) {
		return repo.readDeliveryPhoto(ctx, a)
	}
	return nil, nil
}

func photoReadyMatches(a Asset, b deliveryPhotoRecord) bool {
	return a.State == StateReady && a.Version == 3 && a.ReadyAt != nil && a.ProcessedAt != nil && b.sealed != nil && a.ReadyAt.Equal(*b.sealed) && a.ProcessedAt.Equal(*b.sealed) &&
		b.original != nil && validSignatureOriginalVersionID(*b.original) && b.derived != nil && validSignatureOriginalVersionID(*b.derived) && b.derivedSHA != nil && a.SHA256 == *b.derivedSHA &&
		b.derivedKind != nil && a.ContentType == *b.derivedKind && b.derivedSize != nil && a.SizeBytes == *b.derivedSize &&
		a.ProcessingSourceSHA256 == b.checksum && a.PrivateProcessingVersion == PrivateProcessingVersion && a.ObjectKey == b.key+"/"+PrivateProcessingVersion+"/"+b.checksum
}

func (s *Service) completeDeliveryPhoto(ctx context.Context, a Asset, b deliveryPhotoRecord) (Asset, error) {
	if !a.CreatedAt.Equal(b.created) || !a.UploadExpiresAt.Equal(b.expires) {
		return Asset{}, ErrDependency
	}
	if a.State == StateReady {
		if !photoReadyMatches(a, b) {
			return Asset{}, ErrDependency
		}
		return a, nil
	}
	if a.State == StateRejected {
		return a, nil
	}
	if a.State == StateExpired {
		return Asset{}, ErrExpired
	}
	if a.State == StatePendingScan && a.Version == 2 && b.original != nil && b.queued != nil {
		return a, nil
	}
	if a.State != StatePendingUpload || a.Version != 1 || a.ObjectKey != b.key {
		return Asset{}, ErrConflict
	}
	p := s.deliveryPhoto
	if !p.matches(a) || p.binding.GenerationID != b.namespace || p.fingerprint != b.fingerprint {
		return Asset{}, ErrDependency
	}
	if !s.clock().UTC().Before(a.UploadExpiresAt) {
		err := p.repository.closeDeliveryPhoto(ctx, a, b, nil, StateExpired, "")
		return s.deliveryPhotoResult(ctx, a, err)
	}
	v, err := p.storage.InspectPhotoOriginal(ctx, a)
	if errors.Is(err, ErrInvalidRequest) || (err == nil && !metadataMatches(a, v.Metadata)) {
		err = p.repository.closeDeliveryPhoto(ctx, a, b, nil, StateRejected, "UPLOAD_METADATA_MISMATCH")
		return s.deliveryPhotoResult(ctx, a, err)
	}
	if err != nil || !validSignatureOriginalVersionID(v.VersionID) {
		return Asset{}, ErrDependency
	}
	err = p.repository.queueDeliveryPhoto(ctx, a, b, v)
	return s.deliveryPhotoResult(ctx, a, err)
}

func (s *Service) deliveryPhotoResult(ctx context.Context, original Asset, writeErr error) (Asset, error) {
	a, err := s.repository.Get(ctx, original.TenantID, original.OwnerID, original.ID)
	if err != nil {
		return Asset{}, ErrDependency
	}
	b, err := s.readDeliveryPhoto(ctx, a)
	if err != nil || b == nil {
		return Asset{}, ErrDependency
	}
	if a.State == StateReady && photoReadyMatches(a, *b) || a.State == StateRejected {
		return a, nil
	}
	if a.State == StateExpired {
		return Asset{}, ErrExpired
	}
	if a.State == StatePendingScan && a.Version == 2 && b.original != nil && b.queued != nil {
		return a, nil
	}
	if writeErr != nil {
		return Asset{}, writeErr
	}
	return Asset{}, ErrConflict
}

func (s *Service) processBoundDeliveryPhoto(ctx context.Context, job ProcessingJob, a Asset) (bool, error) {
	b, err := s.readDeliveryPhoto(ctx, a)
	if err != nil {
		return true, err
	}
	if b == nil {
		return false, nil
	}
	p := s.deliveryPhoto
	if err := s.authorizeSignatureRestoreScope(ctx, a); err != nil {
		return true, err
	}
	if !p.matches(a) || b.namespace != p.binding.GenerationID || b.fingerprint != p.fingerprint || a.State != StatePendingScan || a.Version != 2 || b.original == nil || b.queued == nil || a.ProcessingSourceSHA256 != b.checksum {
		return true, ErrDependency
	}
	raw := a
	raw.ObjectKey = b.key
	raw.ContentType = b.kind
	raw.SizeBytes = b.size
	raw.SHA256 = b.checksum
	original := DeliveryPhotoVersion{VersionID: *b.original, Metadata: ObjectMetadata{ContentType: b.kind, SizeBytes: b.size, SHA256: b.checksum}}
	input, err := p.storage.ReadPhotoOriginal(ctx, raw, original)
	if err != nil {
		return true, err
	}
	reject := func(reason string) (bool, error) {
		writeErr := p.repository.closeDeliveryPhoto(ctx, a, *b, &job, StateRejected, safeReason(reason))
		got, readErr := s.deliveryPhotoResult(ctx, a, writeErr)
		if readErr == nil && got.State == StateRejected {
			return true, nil
		}
		if readErr != nil {
			return true, readErr
		}
		return true, ErrConflict
	}
	scan, err := p.scanner.ScanDeliveryPhoto(ctx, input)
	if err != nil {
		return true, ErrDependency
	}
	if !scan.Clean {
		return reject(scan.ReasonCode)
	}
	if !validDeliveryPhotoBytes(input, raw.ContentType) {
		return reject("DELIVERY_PHOTO_INVALID")
	}
	derived, found, err := p.storage.InspectPhotoProcessed(ctx, raw)
	if err != nil {
		return true, err
	}
	var output []byte
	if found {
		output, err = p.storage.ReadPhotoProcessed(ctx, raw, derived)
		if err != nil {
			return true, err
		}
		if !validDeliveryPhotoBytes(output, derived.Metadata.ContentType) {
			return reject("DELIVERY_PHOTO_INVALID")
		}
	} else {
		processed, err := p.processor.ProcessDeliveryPhoto(ctx, input, raw.ContentType)
		if errors.Is(err, ErrInvalidRequest) {
			return reject("DELIVERY_PHOTO_INVALID")
		}
		if err != nil {
			return true, ErrDependency
		}
		processed, err = sanitizeDeliveryPhoto(ctx, processed.Payload, processed.ContentType)
		if errors.Is(err, ErrInvalidRequest) {
			return reject("DELIVERY_PHOTO_INVALID")
		}
		if err != nil {
			return true, ErrDependency
		}
		output = processed.Payload
		scan, err = p.scanner.ScanDeliveryPhoto(ctx, output)
		if err != nil {
			return true, ErrDependency
		}
		if !scan.Clean {
			return reject(scan.ReasonCode)
		}
		derived, err = p.storage.PublishPhotoProcessed(ctx, raw, processed.ContentType, output)
		if err != nil {
			return true, err
		}
		if !validSignatureOriginalVersionID(derived.VersionID) || derived.Metadata.ContentType != processed.ContentType || derived.Metadata.SizeBytes != int64(len(output)) || derived.Metadata.SHA256 != photoPayloadSHA(output) {
			return true, ErrDependency
		}
	}
	if found {
		scan, err = p.scanner.ScanDeliveryPhoto(ctx, output)
		if err != nil {
			return true, ErrDependency
		}
		if !scan.Clean {
			return reject(scan.ReasonCode)
		}
	}
	writeErr := p.repository.finishDeliveryPhoto(ctx, a, *b, job, derived)
	got, err := s.deliveryPhotoResult(ctx, a, writeErr)
	if err != nil {
		return true, err
	}
	actual, readErr := s.readDeliveryPhoto(ctx, got)
	if readErr != nil || actual == nil {
		return true, ErrDependency
	}
	if !photoReadyMatches(got, *actual) || actual.derived == nil || *actual.derived != derived.VersionID || got.SHA256 != derived.Metadata.SHA256 || got.ContentType != derived.Metadata.ContentType || got.SizeBytes != derived.Metadata.SizeBytes {
		return true, ErrConflict
	}
	return true, nil
}
