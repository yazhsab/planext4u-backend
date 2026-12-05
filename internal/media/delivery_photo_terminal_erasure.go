//go:build linux || darwin

package media

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

// TerminalPhotoErasureAuthorization must hold the fresh owner transaction,
// independently signed review and writer fence throughout provider execution.
// Its protected reservation is checked independently of that callback.
type TerminalPhotoErasureAuthorization struct {
	Evidence       TerminalPhotoEvidenceDocument
	Inventory      TerminalPhotoInventory
	Intent         mediaerasurejournal.TerminalPhotoErasureIntent
	CheckExclusive func(context.Context) error
}

func (i TerminalPhotoInventory) ManifestSHA256() string {
	return terminalPhotoJSONSHA256(i)
}

// TerminalPhotoErasureProofSHA256 is the deterministic checksum for a
// successful observation of erasure. It alone provides no authority.
func TerminalPhotoErasureProofSHA256(intent mediaerasurejournal.TerminalPhotoErasureIntent) string {
	sum := sha256.Sum256([]byte("P4U_TERMINAL_PHOTO_EXACT_ERASURE_V1\n" + terminalPhotoJSONSHA256(intent)))
	return hex.EncodeToString(sum[:])
}

func terminalPhotoJSONSHA256(value any) string {
	body, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

type terminalPhotoDeleteStep struct {
	bucket  string
	key     string
	part    int
	version PhotoRecoveryVersion
}

// Validate checks that the exact authorization can be turned into scoped
// version operations before the independent signer reserves it.
func (auth TerminalPhotoErasureAuthorization) Validate(cfg S3PhotoBundleRecoveryConfig) error {
	_, err := auth.versionDeleteSteps(cfg)
	return err
}

func (auth TerminalPhotoErasureAuthorization) versionDeleteSteps(cfg S3PhotoBundleRecoveryConfig) ([]terminalPhotoDeleteStep, error) {
	if !cfg.valid() || auth.CheckExclusive == nil || !auth.Intent.Valid() {
		return nil, ErrInvalidRequest
	}
	r, grant := auth.Evidence.Request, auth.Evidence.Grant
	original, processed, err := grant.ObjectKeys(r)
	binding := cfg.Binding
	bindingSHA, bindingErr := binding.Fingerprint()
	if err != nil || bindingErr != nil || bindingSHA != r.DescriptorSHA256 ||
		binding.TenantID != r.TenantID || binding.GenerationID != r.NamespaceID ||
		auth.Evidence.ReferenceProof != TerminalPhotoReferenceProofVersion ||
		auth.Intent.Asset != (mediaerasurejournal.Scope{TenantID: r.TenantID.String(), Country: "IN",
			SubjectID: grant.OwnerID, AssetID: r.AssetID.String(), NamespaceID: r.NamespaceID.String()}) ||
		auth.Intent.Pin.Scope.NamespaceSHA256 != r.DescriptorSHA256 ||
		terminalPhotoJSONSHA256(auth.Evidence) != auth.Intent.EvidenceSHA256 ||
		auth.Inventory.ManifestSHA256() != auth.Intent.VersionManifestSHA256 {
		return nil, ErrVersionPurgeBlocked
	}
	return terminalPhotoDeleteSteps(binding, auth.Inventory, original, processed, r.CutoffAt)
}

// EraseTerminalPhotoVersions deletes only the reviewed keys and version IDs,
// with payloads first and the reviewed delete markers last. A lost response
// can be retried against an independently protected, exact reservation. No
// scope release or protected restore adoption occurs in this operation.
func EraseTerminalPhotoVersions(ctx context.Context, base aws.Config, cfg S3PhotoBundleRecoveryConfig, readRole string,
	store *mediaerasurejournal.CheckpointStore, auth TerminalPhotoErasureAuthorization, clock func() time.Time) (string, error) {
	if ctx == nil || store == nil || clock == nil {
		return "", ErrInvalidRequest
	}
	steps, err := auth.versionDeleteSteps(cfg)
	if err != nil {
		return "", err
	}
	r, grant, binding := auth.Evidence.Request, auth.Evidence.Grant, cfg.Binding
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	check := func(ctx context.Context) error {
		if err := auth.CheckExclusive(ctx); err != nil {
			return err
		}
		return store.CheckPendingTerminalPhotoErasure(ctx, auth.Intent)
	}
	if err := check(ctx); err != nil {
		return "", err
	}
	reader, err := NewS3TerminalPhotoInventoryReader(ctx, base, cfg, readRole, clock)
	if err != nil {
		return "", err
	}
	observe := func() (int, error) {
		fresh, err := reader.Inspect(ctx, r, grant, check)
		if err != nil {
			return 0, err
		}
		return terminalPhotoDeletedPrefix(auth.Inventory, fresh, steps)
	}
	prefix, err := observe()
	if err != nil {
		return "", err
	}
	for index := prefix; index < len(steps); index++ {
		part := steps[index]
		if err := check(ctx); err != nil {
			return "", err
		}
		policy, session, err := photoRecoverySessionPolicy(binding, part.bucket, part.key, part.version.VersionID, "")
		if err != nil {
			return "", err
		}
		scoped, err := scopedPrivateMediaRoleConfig(ctx, base, binding.Partition, binding.AccountID, cfg.RecoveryRoleARN, session, policy)
		if err != nil {
			return "", err
		}
		writer, err := boundPrivateMediaS3Client(s3.NewFromConfig(scoped), binding.Region)
		if err != nil {
			return "", err
		}
		current, err := observe()
		if err != nil || current != index {
			return "", ErrVersionPurgeBlocked
		}
		if err := check(ctx); err != nil {
			return "", err
		}
		objects := S3Adapter{bucket: part.bucket, client: signaturePurgeOwnerClient{client: writer, owner: aws.String(binding.AccountID)}}
		if err := objects.deleteListedVersion(ctx, part.key, ObjectVersionEntry{VersionID: part.version.VersionID, DeleteMarker: part.version.DeleteMarker}); err != nil {
			return "", err
		}
		current, err = observe()
		if err != nil || current != index+1 {
			return "", ErrVersionPurgeBlocked
		}
	}
	if err := check(ctx); err != nil {
		return "", err
	}
	return TerminalPhotoErasureProofSHA256(auth.Intent), nil
}

func terminalPhotoDeleteSteps(binding DeliveryPhotoStorageBinding, inventory TerminalPhotoInventory,
	original, processed string, cutoff time.Time) ([]terminalPhotoDeleteStep, error) {
	parts := [2]TerminalPhotoObjectInventory{inventory.Original, inventory.Processed}
	buckets, keys := [2]string{binding.OriginalBucket, binding.ProcessedBucket}, [2]string{original, processed}
	var payloads, markers []terminalPhotoDeleteStep
	for i, part := range parts {
		if part.Versions == nil || len(part.Versions) == 0 && (part.CurrentVersionID != "" || part.CurrentETag != "") {
			return nil, ErrVersionPurgeBlocked
		}
		last := ""
		var current bool
		for _, version := range part.Versions {
			if version.VersionID <= last || version.LastModified.IsZero() || version.LastModified.After(cutoff) {
				return nil, ErrVersionPurgeBlocked
			}
			if _, _, err := photoRecoverySessionPolicy(binding, buckets[i], keys[i], version.VersionID, ""); err != nil {
				return nil, ErrVersionPurgeBlocked
			}
			if version.VersionID == part.CurrentVersionID {
				current = true
				if version.DeleteMarker && part.CurrentETag != "" ||
					!version.DeleteMarker && !strongSignatureRecoveryETag.MatchString(part.CurrentETag) {
					return nil, ErrVersionPurgeBlocked
				}
			}
			step := terminalPhotoDeleteStep{bucket: buckets[i], key: keys[i], part: i, version: version}
			if version.DeleteMarker {
				markers = append(markers, step)
			} else {
				payloads = append(payloads, step)
			}
			last = version.VersionID
		}
		if len(part.Versions) > 0 && !current {
			return nil, ErrVersionPurgeBlocked
		}
	}
	return append(payloads, markers...), nil
}

func terminalPhotoDeletedPrefix(approved, fresh TerminalPhotoInventory, steps []terminalPhotoDeleteStep) (int, error) {
	inspected := [2]TerminalPhotoObjectInventory{approved.Original, approved.Processed}
	live := [2]TerminalPhotoObjectInventory{fresh.Original, fresh.Processed}
	present := [2]map[string]PhotoRecoveryVersion{}
	for i, part := range live {
		if slices.ContainsFunc(part.Versions, func(version PhotoRecoveryVersion) bool {
			return version.VersionID == inspected[i].CurrentVersionID
		}) && (part.CurrentVersionID != inspected[i].CurrentVersionID || part.CurrentETag != inspected[i].CurrentETag) {
			return 0, ErrVersionPurgeBlocked
		}
		present[i] = make(map[string]PhotoRecoveryVersion, len(part.Versions))
		for _, version := range part.Versions {
			present[i][version.VersionID] = version
		}
	}
	prefix := 0
	havePresent := false
	for _, step := range steps {
		actual, found := present[step.part][step.version.VersionID]
		if !found {
			if havePresent {
				return 0, ErrVersionPurgeBlocked
			}
			prefix++
			continue
		}
		if actual.DeleteMarker != step.version.DeleteMarker || !actual.LastModified.Equal(step.version.LastModified) {
			return 0, ErrVersionPurgeBlocked
		}
		delete(present[step.part], step.version.VersionID)
		// No later version may disappear while an earlier reviewed one remains.
		havePresent = true
	}
	if len(present[0]) != 0 || len(present[1]) != 0 {
		return 0, ErrVersionPurgeBlocked
	}
	return prefix, nil
}
