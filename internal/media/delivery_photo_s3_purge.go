package media

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

type DeliveryPhotoPurgeJournal interface {
	JournalID() string
	CheckMount(context.Context) error
	Read(context.Context, mediaerasurejournal.Lookup) (mediaerasurejournal.Status, error)
}

type DeliveryPhotoPurgeCheckpoint interface {
	ProtectReceipt(context.Context, string, string, mediaerasurejournal.Lookup, string, string) error
}

type S3DeliveryPhotoPurger struct {
	provider   *deliveryPhotoProvider
	journal    DeliveryPhotoPurgeJournal
	checkpoint DeliveryPhotoPurgeCheckpoint
	descriptor string
	sealKey    []byte
}

func NewS3DeliveryPhotoPurger(ctx context.Context, base aws.Config, binding DeliveryPhotoStorageBinding, sealKey []byte,
	journal DeliveryPhotoPurgeJournal, checkpoint DeliveryPhotoPurgeCheckpoint, journalDescriptor string, clock func() time.Time) (*S3DeliveryPhotoPurger, error) {
	if ctx == nil || journal == nil || checkpoint == nil || !canonicalSignatureUUID(journal.JournalID()) ||
		journal.JournalID() == binding.GenerationID.String() || !validSignaturePurgeDigest(journalDescriptor) || len(sealKey) < 32 || len(sealKey) > 64 {
		return nil, ErrInvalidRequest
	}
	if err := journal.CheckMount(ctx); err != nil {
		return nil, ErrDependency
	}
	provider, err := newDeliveryPhotoProvider(ctx, base, binding, binding.ErasureRoleARN, photoPurgeRoleSession, clock)
	if err != nil {
		return nil, err
	}
	return &S3DeliveryPhotoPurger{provider: provider, journal: journal, checkpoint: checkpoint, descriptor: journalDescriptor, sealKey: append([]byte(nil), sealKey...)}, nil
}

// PurgePhotoBundle requires current owner locks and an exact, independently
// journaled two-object plan. It protects PENDING before any provider mutation,
// fences both objects before version deletion, and never deletes a barrier.
func (p *S3DeliveryPhotoPurger) PurgePhotoBundle(ctx context.Context, asset Asset, lookup mediaerasurejournal.Lookup, pendingSHA string, cutoff time.Time) (string, error) {
	if ctx == nil || p == nil || p.provider == nil || !photoPurgeAsset(asset) || cutoff.IsZero() || !validSignaturePurgeDigest(pendingSHA) {
		return "", ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, versionPurgeTimeout)
	defer cancel()
	if err := p.journal.CheckMount(ctx); err != nil {
		return "", ErrDependency
	}
	status, err := p.journal.Read(ctx, lookup)
	if err != nil {
		return "", ErrDependency
	}
	if !status.Pending.Valid() || status.Pending.SHA256 != pendingSHA || status.Pending.Pending.Lookup() != lookup {
		return "", ErrVersionPurgeBlocked
	}
	pending := status.Pending.Pending
	anchor := pending.Anchor
	parts, anchorSHA, err := p.provider.parts(anchor, asset)
	if err != nil {
		return "", err
	}
	if !anchor.UploadExpiresAt.Equal(asset.UploadExpiresAt) || anchor.LastRetainedAt.Before(*asset.ReadyAt) || anchor.LastRetainedAt.Before(*asset.ProcessedAt) {
		return "", ErrVersionPurgeBlocked
	}
	now := p.provider.clock().UTC()
	if now.IsZero() || now.Year() < 1 || now.Year() > 9999 {
		return "", ErrDependency
	}
	cutoff = earliestSignatureTime(cutoff, pending.CutoffAt, now)
	if anchor.LastRetainedAt.After(cutoff) || anchor.UploadExpiresAt.After(now) {
		return "", ErrVersionPurgeBlocked
	}
	var verifiedSHA string
	if status.Verified != nil {
		if !status.Verified.Valid() || status.Verified.Verified.Lookup != lookup || status.Verified.Verified.PendingSHA256 != pendingSHA || status.Verified.Verified.ObservedAt.Before(pending.AuthorizedAt) {
			return "", ErrVersionPurgeBlocked
		}
		verifiedSHA = status.Verified.SHA256
	}
	if err := p.checkpoint.ProtectReceipt(ctx, p.journal.JournalID(), p.descriptor, lookup, pendingSHA, verifiedSHA); err != nil {
		return "", ErrDependency
	}
	if err := p.provider.ready(ctx); err != nil {
		return "", err
	}
	root := objectKey(anchor.Scope.TenantID, anchor.Scope.SubjectID, anchor.Scope.AssetID)
	for i := range parts {
		part := &parts[i]
		part.seal = photoBarrierSeal(p.sealKey, p.provider.binding, part.store.bucket, part.asset.ObjectKey, anchorSHA)
		if err := checkPhotoObjectPaths(ctx, part.store, root, part.asset.ObjectKey); err != nil {
			return "", err
		}
		if err := part.prepare(ctx, cutoff, status.Verified != nil); err != nil {
			return "", err
		}
	}
	// A hold or too-young version in either object prevents every barrier PUT
	// and version deletion in the bundle.
	for i := range parts {
		part := &parts[i]
		if part.barrier == "" {
			part.barrier, err = p.provider.putBarrier(ctx, part.asset.ObjectKey, part.store.bucket, aws.ToString(part.head.ETag), part.seal)
			if err != nil {
				return "", err
			}
			if part.barrier == part.version {
				return "", ErrDependency
			}
			if _, exists := part.remaining[part.barrier]; exists {
				return "", ErrDependency
			}
		}
	}
	if err := verifyPhotoParts(ctx, parts); err != nil {
		return "", err
	}
	proof := photoPurgeProof(anchorSHA, pendingSHA, parts[0].barrier, parts[1].barrier)
	if status.Verified != nil && status.Verified.Verified.ProofSHA256 != proof {
		return "", ErrVersionPurgeBlocked
	}
	for i := range parts {
		part := &parts[i]
		for n := len(part.data) - 1; n >= 0; n-- {
			if err := verifyPhotoParts(ctx, parts); err != nil {
				return "", err
			}
			if err := part.store.deleteListedVersion(ctx, part.asset.ObjectKey, part.data[n]); err != nil {
				return "", err
			}
			delete(part.remaining, part.data[n].VersionID)
		}
		for _, item := range part.markers {
			if err := verifyPhotoParts(ctx, parts); err != nil {
				return "", err
			}
			if err := part.store.deleteListedVersion(ctx, part.asset.ObjectKey, item); err != nil {
				return "", err
			}
			delete(part.remaining, item.VersionID)
		}
	}
	if err := verifyPhotoParts(ctx, parts); err != nil {
		return "", err
	}
	if err := p.provider.ready(ctx); err != nil {
		return "", err
	}
	for _, part := range parts {
		if err := checkPhotoObjectPaths(ctx, part.store, root, part.asset.ObjectKey); err != nil {
			return "", err
		}
	}
	return proof, nil
}

func photoPurgeAsset(a Asset) bool {
	return validPersistentAsset(a) && a.Country == "IN" && a.Purpose == PurposeDeliveryPhoto && a.State == StateDeleted && a.Version == 4 &&
		a.ReadyAt != nil && !a.ReadyAt.IsZero() && a.ProcessedAt != nil && !a.ProcessedAt.IsZero() && a.PrivateProcessingVersion == PrivateProcessingVersion &&
		a.VisualProcessingVersion == "" && validSignaturePurgeDigest(a.ProcessingSourceSHA256) && a.RejectedCode == "" &&
		!a.ProcessedAt.After(*a.ReadyAt) && !a.CreatedAt.After(*a.ProcessedAt)
}

type photoPurgePart struct {
	store                            *S3Adapter
	asset                            Asset
	version, checksum, seal, barrier string
	head                             *s3.HeadObjectOutput
	exactMetadata                    bool
	remaining                        map[string]ObjectVersionEntry
	data, markers                    []ObjectVersionEntry
}

func (p *deliveryPhotoProvider) parts(anchor mediaerasurejournal.Anchor, asset Asset) ([]photoPurgePart, string, error) {
	anchorSHA, err := mediaerasurejournal.AnchorDigest(anchor)
	fingerprint, bindingErr := p.binding.Fingerprint()
	if err != nil || bindingErr != nil || anchor.Cohort != mediaerasurejournal.CohortUnusedDeliveryPhoto || anchor.Scope.TenantID != p.binding.TenantID.String() || anchor.Scope.Country != "IN" ||
		anchor.Scope.NamespaceID != p.binding.GenerationID.String() || anchor.NamespaceSHA256 != fingerprint || anchor.Scope.AssetID != asset.ID || anchor.Scope.SubjectID != asset.OwnerID ||
		anchor.ResourceID != asset.ResourceID || asset.TenantID != anchor.Scope.TenantID || asset.Country != anchor.Scope.Country || asset.ProcessingSourceSHA256 != anchor.ProviderSHA256 ||
		asset.SHA256 != anchor.PhotoBundle.DerivedSHA256 || asset.PrivateProcessingVersion != anchor.PhotoBundle.ProcessingVersion {
		return nil, "", ErrInvalidRequest
	}
	root := objectKey(anchor.Scope.TenantID, anchor.Scope.SubjectID, anchor.Scope.AssetID)
	if asset.ObjectKey != root+"/"+PrivateProcessingVersion+"/"+anchor.ProviderSHA256 {
		return nil, "", ErrInvalidRequest
	}
	original := asset
	original.ObjectKey = root
	original.PrivateProcessingVersion = ""
	original.ProcessingSourceSHA256 = ""
	original.ProcessedAt = nil
	original.SHA256 = anchor.ProviderSHA256
	return []photoPurgePart{{store: p.original, asset: original, version: anchor.ProviderVersionID, checksum: anchor.ProviderSHA256},
		{store: p.processed, asset: asset, version: anchor.PhotoBundle.DerivedVersionID, checksum: anchor.PhotoBundle.DerivedSHA256, exactMetadata: true}}, anchorSHA, nil
}

func (part *photoPurgePart) prepare(ctx context.Context, cutoff time.Time, verified bool) error {
	head, err := headSignatureOriginal(ctx, part.store, part.asset.ObjectKey)
	if err != nil {
		return err
	}
	part.head = head
	if head.Metadata[barrierMetadataKey] != "" || aws.ToString(head.ContentType) == barrierContentType {
		if !validSignaturePurgeBarrier(head, part.seal) || aws.ToString(head.VersionId) == part.version {
			return ErrVersionPurgeBlocked
		}
		part.barrier = aws.ToString(head.VersionId)
	} else if verified || aws.ToString(head.VersionId) != part.version || !validInventoryToken(aws.ToString(head.ETag)) || !part.matchesHead(head) {
		return ErrVersionPurgeBlocked
	}
	entries, err := signaturePurgeInventory(ctx, part.store, part.asset)
	if err != nil {
		return err
	}
	part.remaining = make(map[string]ObjectVersionEntry, len(entries))
	currentFound := false
	for _, item := range entries {
		if item.VersionID == aws.ToString(head.VersionId) {
			if item.DeleteMarker {
				return ErrDependency
			}
			currentFound = true
		}
		if item.VersionID == part.barrier {
			continue
		}
		if _, exists := part.remaining[item.VersionID]; exists {
			return ErrDependency
		}
		if item.LastModified.IsZero() || item.LastModified.After(cutoff) || verified || (item.DeleteMarker && item.VersionID == part.version) {
			return ErrVersionPurgeBlocked
		}
		part.remaining[item.VersionID] = item
		if item.DeleteMarker {
			part.markers = append(part.markers, item)
			continue
		}
		if part.barrier != "" && item.VersionID == part.version {
			pinned, err := part.store.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(part.store.bucket), Key: aws.String(part.asset.ObjectKey), VersionId: aws.String(item.VersionID), ChecksumMode: types.ChecksumModeEnabled}, purgeNoRetry)
			if err != nil || pinned == nil || aws.ToString(pinned.VersionId) != item.VersionID || !part.matchesHead(pinned) {
				return ErrVersionPurgeBlocked
			}
		}
		part.data = append(part.data, item)
	}
	if !currentFound {
		return ErrDependency
	}
	if len(part.data) > 0 {
		return part.store.checkVersionProtection(ctx, part.asset.ObjectKey, part.data)
	}
	return nil
}

func (part photoPurgePart) matchesHead(head *s3.HeadObjectOutput) bool {
	if head == nil || aws.ToBool(head.DeleteMarker) || aws.ToString(head.ContentEncoding) != "" || aws.ToString(head.WebsiteRedirectLocation) != "" || head.ChecksumType != types.ChecksumTypeFullObject ||
		aws.ToInt64(head.ContentLength) < 1 || aws.ToInt64(head.ContentLength) > 10<<20 {
		return false
	}
	checksum, err := base64.StdEncoding.DecodeString(aws.ToString(head.ChecksumSHA256))
	if err != nil || len(checksum) != 32 || hex.EncodeToString(checksum) != part.checksum {
		return false
	}
	kind := aws.ToString(head.ContentType)
	if kind != "image/jpeg" && kind != "image/png" {
		return false
	}
	return !part.exactMetadata || (kind == part.asset.ContentType && aws.ToInt64(head.ContentLength) == part.asset.SizeBytes)
}

func verifyPhotoParts(ctx context.Context, parts []photoPurgePart) error {
	for _, part := range parts {
		if _, err := verifySignatureBarrier(ctx, part.store, part.asset, part.barrier, part.seal, part.remaining); err != nil {
			return err
		}
	}
	return nil
}

func (p *deliveryPhotoProvider) putBarrier(ctx context.Context, key, bucket, etag, seal string) (string, error) {
	result, err := p.client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), ExpectedBucketOwner: aws.String(p.binding.AccountID),
		Body: strings.NewReader(""), ContentLength: aws.Int64(0), ContentType: aws.String(barrierContentType), ChecksumSHA256: aws.String(signatureEmptySHA256),
		IfMatch: aws.String(etag), Metadata: map[string]string{barrierMetadataKey: seal}}, purgeNoRetry)
	if err != nil || result == nil || !validSignatureOriginalVersionID(aws.ToString(result.VersionId)) {
		return "", ErrDependency
	}
	return *result.VersionId, nil
}

func photoBarrierSeal(key []byte, binding DeliveryPhotoStorageBinding, bucket, object, anchor string) string {
	fingerprint, _ := binding.Fingerprint()
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte("P4U_DELIVERY_PHOTO_WRITE_BARRIER_V1\n" + fingerprint + "\n" + bucket + "\n" + object + "\n" + anchor))
	return hex.EncodeToString(mac.Sum(nil))
}

func photoPurgeProof(anchor, pending, original, processed string) string {
	sum := sha256.Sum256([]byte("P4U_DELIVERY_PHOTO_ERASURE_BUNDLE_PROOF_V1\n" + anchor + "\n" + pending + "\n" + original + "\n" + processed))
	return hex.EncodeToString(sum[:])
}

func checkPhotoObjectPaths(ctx context.Context, store *S3Adapter, root, expected string) error {
	client, ok := store.client.(s3VersionInventoryAPI)
	if !ok {
		return ErrDependency
	}
	var cursor objectVersionCursor
	seen := map[objectVersionCursor]bool{}
	for page := 0; page < versionInventoryMaxPages; page++ {
		input := &s3.ListObjectVersionsInput{Bucket: aws.String(store.bucket), Prefix: aws.String(root), MaxKeys: aws.Int32(versionInventoryPageSize)}
		if cursor.key != "" {
			input.KeyMarker = aws.String(cursor.key)
			if cursor.version != "" {
				input.VersionIdMarker = aws.String(cursor.version)
			}
		}
		result, err := client.ListObjectVersions(ctx, input, purgeNoRetry)
		if err != nil || result == nil || ctx.Err() != nil || result.IsTruncated == nil || len(result.CommonPrefixes) != 0 ||
			len(result.Versions)+len(result.DeleteMarkers) > versionInventoryPageSize {
			return ErrDependency
		}
		keys := make([]string, 0, len(result.Versions)+len(result.DeleteMarkers))
		for _, v := range result.Versions {
			keys = append(keys, aws.ToString(v.Key))
		}
		for _, v := range result.DeleteMarkers {
			keys = append(keys, aws.ToString(v.Key))
		}
		for _, key := range keys {
			if !strings.HasPrefix(key, root) {
				return ErrDependency
			}
			if (key == root || strings.HasPrefix(key, root+"/")) && key != expected {
				return ErrVersionPurgeBlocked
			}
		}
		if !aws.ToBool(result.IsTruncated) {
			return nil
		}
		next := objectVersionCursor{key: aws.ToString(result.NextKeyMarker), version: aws.ToString(result.NextVersionIdMarker)}
		if !strings.HasPrefix(next.key, root) || !validInventoryToken(next.key) || next.key < cursor.key ||
			(next.version != "" && !validInventoryToken(next.version)) || (next.key == root && next.version == "") || next == cursor || seen[next] {
			return ErrDependency
		}
		seen[next] = true
		cursor = next
	}
	return ErrDependency
}
