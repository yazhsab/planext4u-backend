//go:build linux || darwin

package media

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
	"github.com/yazhsab/planext4u-backend/internal/mediawriterfence"
)

type LegacyTerminalPhotoErasurePlan struct {
	Format                string                                    `json:"format"`
	Scope                 mediawriterfence.LegacyTerminalPhotoScope `json:"scope"`
	ProvenanceSHA256      string                                    `json:"provenance_sha256"`
	VersionManifestSHA256 string                                    `json:"version_manifest_sha256"`
	RecoveryRoleARN       string                                    `json:"recovery_role_arn"`
	PayloadVersions       int                                       `json:"payload_versions"`
	DeleteMarkers         int                                       `json:"delete_markers"`
}

func (p LegacyTerminalPhotoErasurePlan) SHA256() string { return terminalPhotoJSONSHA256(p) }

func (i LegacyPhotoInventory) ManifestSHA256() string { return terminalPhotoJSONSHA256(i) }

func legacyKeyDigest(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// NewLegacyTerminalPhotoErasurePlan fixes the inspection evidence, storage
// scope, version order, and independently permissioned delete role.
func NewLegacyTerminalPhotoErasurePlan(scope mediawriterfence.LegacyTerminalPhotoScope, binding LegacyPhotoStorageBinding,
	evidence LegacyTerminalPhotoEvidence, inventory LegacyPhotoInventory, provenanceSHA256, recoveryRole string) (LegacyTerminalPhotoErasurePlan, error) {
	root, processed, err := evidence.ObjectKeys()
	fingerprint, bindingErr := binding.Fingerprint()
	roleCheck := DeliveryPhotoStorageBinding{Partition: binding.Partition, AccountID: binding.AccountID}
	r := evidence.Request
	processedSHA := ""
	if processed != "" {
		processedSHA = legacyKeyDigest(processed)
	}
	if err != nil || bindingErr != nil || !validSignaturePurgeDigest(provenanceSHA256) ||
		!roleCheck.validRole(recoveryRole) || strings.EqualFold(recoveryRole[strings.LastIndex(recoveryRole, "/")+1:],
		binding.ReaderRole[strings.LastIndex(binding.ReaderRole, "/")+1:]) ||
		!scope.Valid() || scope.TenantID != binding.TenantID.String() || scope.NamespaceID != binding.GenerationID.String() ||
		r.TenantID != binding.TenantID || r.NamespaceID != binding.GenerationID || scope.StorageBindingSHA256 != fingerprint ||
		r.DescriptorSHA256 != fingerprint || scope.OwnerEvidenceSHA256 != terminalPhotoJSONSHA256(evidence) ||
		scope.RootKeySHA256 != legacyKeyDigest(root) || scope.ProcessedKeySHA256 != processedSHA ||
		!scope.GrantCreatedAt.Equal(evidence.GrantCreatedAt) || !scope.RetainedAt.Equal(evidence.RetainedAt()) ||
		!scope.CutoffAt.Equal(r.CutoffAt) || scope.DrainSeconds != r.DrainSeconds {
		return LegacyTerminalPhotoErasurePlan{}, ErrVersionPurgeBlocked
	}
	if _, err := legacyPhotoDeleteSteps(inventory, evidence, root, processed); err != nil {
		return LegacyTerminalPhotoErasurePlan{}, err
	}
	plan := LegacyTerminalPhotoErasurePlan{
		Format: "P4U_LEGACY_TERMINAL_PHOTO_ERASURE_PLAN_V1", Scope: scope, ProvenanceSHA256: provenanceSHA256,
		VersionManifestSHA256: inventory.ManifestSHA256(), RecoveryRoleARN: recoveryRole,
	}
	for _, version := range inventory.Versions {
		if version.DeleteMarker {
			plan.DeleteMarkers++
		} else {
			plan.PayloadVersions++
		}
	}
	return plan, nil
}

func legacyPhotoDeleteSteps(inventory LegacyPhotoInventory, evidence LegacyTerminalPhotoEvidence, root, processed string) ([]LegacyPhotoVersion, error) {
	if inventory.Versions == nil ||
		(inventory.BucketVersioning != types.BucketVersioningStatusEnabled && inventory.BucketVersioning != types.BucketVersioningStatusSuspended) ||
		(inventory.MFADelete != "" && inventory.MFADelete != types.MFADeleteStatusDisabled) {
		return nil, ErrVersionPurgeBlocked
	}
	var last objectVersionCursor
	var older, latest, markers []LegacyPhotoVersion
	counts, current := map[string]int{}, map[string]int{}
	for _, v := range inventory.Versions {
		if (v.Key != root && (processed == "" || v.Key != processed)) ||
			len(v.VersionID) > 1024 || !signatureRecoveryPolicyVersion.MatchString(v.VersionID) ||
			(strings.EqualFold(v.VersionID, "null") && v.VersionID != "null") ||
			(v.Key < last.key || v.Key == last.key && v.VersionID <= last.version) ||
			v.LastModified.IsZero() || v.LastModified.Before(evidence.GrantCreatedAt) ||
			v.LastModified.After(evidence.Request.CutoffAt) {
			return nil, ErrVersionPurgeBlocked
		}
		last = objectVersionCursor{key: v.Key, version: v.VersionID}
		counts[v.Key]++
		if v.Latest {
			current[v.Key]++
		}
		switch {
		case v.DeleteMarker:
			markers = append(markers, v)
		case v.Latest:
			latest = append(latest, v)
		default:
			older = append(older, v)
		}
	}
	for key := range counts {
		if current[key] != 1 {
			return nil, ErrVersionPurgeBlocked
		}
	}
	return append(append(older, latest...), markers...), nil
}

func legacyPhotoDeletedPrefix(approved, fresh LegacyPhotoInventory, steps []LegacyPhotoVersion) (int, error) {
	if approved.BucketVersioning != fresh.BucketVersioning || approved.MFADelete != fresh.MFADelete {
		return 0, ErrVersionPurgeBlocked
	}
	versions := make(map[objectVersionCursor]LegacyPhotoVersion, len(fresh.Versions))
	for _, v := range fresh.Versions {
		id := objectVersionCursor{key: v.Key, version: v.VersionID}
		if _, duplicate := versions[id]; duplicate {
			return 0, ErrVersionPurgeBlocked
		}
		versions[id] = v
	}
	prefix := 0
	for index, want := range steps {
		id := objectVersionCursor{key: want.Key, version: want.VersionID}
		got, found := versions[id]
		if !found {
			if index != prefix {
				return 0, ErrVersionPurgeBlocked
			}
			prefix++
			continue
		}
		if got.DeleteMarker != want.DeleteMarker || !got.LastModified.Equal(want.LastModified) ||
			want.Latest && !got.Latest {
			return 0, ErrVersionPurgeBlocked
		}
		delete(versions, id)
	}
	if len(versions) != 0 {
		return 0, ErrVersionPurgeBlocked
	}
	return prefix, nil
}

type LegacyTerminalPhotoErasureEvidence struct {
	Binding   LegacyPhotoStorageBinding
	Evidence  LegacyTerminalPhotoEvidence
	Inventory LegacyPhotoInventory
	Plan      LegacyTerminalPhotoErasurePlan
}

func (a LegacyTerminalPhotoErasureEvidence) validateIntent(intent mediaerasurejournal.TerminalPhotoErasureIntent) error {
	plan, err := NewLegacyTerminalPhotoErasurePlan(a.Plan.Scope, a.Binding, a.Evidence, a.Inventory,
		a.Plan.ProvenanceSHA256, a.Plan.RecoveryRoleARN)
	r := a.Evidence.Request
	if err != nil || a.Plan != plan || !intent.Valid() ||
		intent.Pin.RestoreID != plan.Scope.RestoreID || intent.Pin.Checkpoint.SHA256 != plan.Scope.CheckpointSHA256 ||
		intent.Pin.Scope.NamespaceSHA256 != plan.Scope.StorageBindingSHA256 ||
		intent.Asset != (mediaerasurejournal.Scope{TenantID: r.TenantID.String(), Country: plan.Scope.Country,
			SubjectID: a.Evidence.OwnerID, AssetID: r.AssetID.String(), NamespaceID: r.NamespaceID.String()}) ||
		intent.EvidenceSHA256 != plan.Scope.OwnerEvidenceSHA256 || intent.PlanSHA256 != plan.SHA256() ||
		intent.InventorySHA256 != plan.ProvenanceSHA256 || intent.VersionManifestSHA256 != plan.VersionManifestSHA256 {
		return ErrVersionPurgeBlocked
	}
	return nil
}

type LegacyTerminalPhotoErasureAuthorization struct {
	LegacyTerminalPhotoErasureEvidence
	Intent         mediaerasurejournal.TerminalPhotoErasureIntent
	Review         *mediawriterfence.LegacyTerminalPhotoErasureReview
	CheckExclusive func(context.Context) error
}

// Validate checks the exact protected plan before a recovery credential can
// be obtained.
func (a LegacyTerminalPhotoErasureAuthorization) Validate() error {
	if a.Review == nil || a.CheckExclusive == nil {
		return ErrVersionPurgeBlocked
	}
	return a.LegacyTerminalPhotoErasureEvidence.validateIntent(a.Intent)
}

// EraseLegacyTerminalPhotoVersions recovers only an observed prefix of a
// protected plan. The caller holds the owner transaction through the final
// inventory and is responsible for separate verification and restore release.
func EraseLegacyTerminalPhotoVersions(ctx context.Context, base aws.Config, store *mediaerasurejournal.CheckpointStore,
	a LegacyTerminalPhotoErasureAuthorization, clock func() time.Time) (string, error) {
	if ctx == nil || store == nil || clock == nil || base.Region != a.Binding.Region {
		return "", ErrInvalidRequest
	}
	if err := a.Validate(); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	check := func(ctx context.Context) error {
		if err := a.CheckExclusive(ctx); err != nil {
			return err
		}
		if err := a.Review.Check(ctx, a.Plan.Scope, a.Intent.PlanSHA256, a.Intent.WriterTrustSHA256, a.Intent.ReviewerTrustSHA256); err != nil {
			return err
		}
		return store.CheckPendingTerminalPhotoErasure(ctx, a.Intent)
	}
	if err := check(ctx); err != nil {
		return "", err
	}
	root, processed, _ := a.Evidence.ObjectKeys()
	steps, err := legacyPhotoDeleteSteps(a.Inventory, a.Evidence, root, processed)
	if err != nil {
		return "", err
	}
	reader, err := openLegacyPhotoReader(ctx, base, a.Binding, root)
	if err != nil {
		return "", err
	}
	observe := func() (int, error) {
		fresh, err := inspectLegacyPhotoInventory(ctx, reader, a.Binding, a.Evidence, root, processed, check)
		if err != nil {
			return 0, err
		}
		return legacyPhotoDeletedPrefix(a.Inventory, fresh, steps)
	}
	prefix, err := observe()
	if err != nil {
		return "", err
	}
	if prefix < len(steps) {
		if err := checkLegacyPhotoProtection(ctx, base, a.Binding, steps[prefix:], check, clock); err != nil {
			return "", err
		}
	}
	for index := prefix; index < len(steps); index++ {
		if err := check(ctx); err != nil {
			return "", err
		}
		step := steps[index]
		writer, err := openLegacyPhotoVersionWriter(ctx, base, a.Binding, a.Plan.RecoveryRoleARN, step)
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
		objects := S3Adapter{bucket: a.Binding.Bucket, client: signaturePurgeOwnerClient{client: writer, owner: aws.String(a.Binding.AccountID)}}
		if err := objects.deleteListedVersion(ctx, step.Key, ObjectVersionEntry{VersionID: step.VersionID, DeleteMarker: step.DeleteMarker}); err != nil {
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
	return TerminalPhotoErasureProofSHA256(a.Intent), nil
}

func openLegacyPhotoVersionWriter(ctx context.Context, base aws.Config, binding LegacyPhotoStorageBinding, role string, step LegacyPhotoVersion) (*s3.Client, error) {
	bucket := "arn:" + binding.Partition + ":s3:::" + binding.Bucket
	policy, err := encodeLegacyPhotoPolicy([]signatureRecoveryPolicyStatement{{
		Effect: "Allow", Action: "s3:DeleteObjectVersion", Resource: bucket + "/" + step.Key,
		Condition: map[string]map[string]string{"StringEquals": {"s3:VersionId": step.VersionID}},
	}})
	if err != nil {
		return nil, err
	}
	return openLegacyPhotoScopedClient(ctx, base, binding, role, "planext4u-legacy-photo-delete", policy)
}

func checkLegacyPhotoProtection(ctx context.Context, base aws.Config, binding LegacyPhotoStorageBinding, versions []LegacyPhotoVersion,
	check func(context.Context) error, clock func() time.Time) error {
	if err := check(ctx); err != nil {
		return err
	}
	bucket := "arn:" + binding.Partition + ":s3:::" + binding.Bucket
	policies := []signatureRecoveryPolicyStatement{{Effect: "Allow", Action: "s3:GetBucketObjectLockConfiguration", Resource: bucket}}
	keys := make(map[string]bool)
	for _, version := range versions {
		if version.DeleteMarker || keys[version.Key] {
			continue
		}
		keys[version.Key] = true
		for _, action := range []string{"s3:GetObjectRetention", "s3:GetObjectLegalHold"} {
			policies = append(policies, signatureRecoveryPolicyStatement{Effect: "Allow", Action: action, Resource: bucket + "/" + version.Key})
		}
	}
	policy, err := encodeLegacyPhotoPolicy(policies)
	if err != nil {
		return err
	}
	client, err := openLegacyPhotoScopedClient(ctx, base, binding, binding.ReaderRole, "planext4u-legacy-photo-retention", policy)
	if err != nil {
		return err
	}
	if err := check(ctx); err != nil {
		return err
	}
	reader := signaturePurgeOwnerClient{client: client, owner: aws.String(binding.AccountID)}
	bucketName := aws.String(binding.Bucket)
	disabled, err := bucketObjectLock(ctx, reader, bucketName)
	if err != nil || disabled {
		return err
	}
	for _, v := range versions {
		if v.DeleteMarker {
			continue
		}
		if err := check(ctx); err != nil {
			return err
		}
		key, versionID := aws.String(v.Key), aws.String(v.VersionID)
		retention, err := reader.GetObjectRetention(ctx, &s3.GetObjectRetentionInput{Bucket: bucketName, Key: key, VersionId: versionID}, purgeNoRetry)
		if !purgeRetentionElapsed(retention, err, clock()) {
			return ErrVersionPurgeBlocked
		}
		if err := check(ctx); err != nil {
			return err
		}
		hold, err := reader.GetObjectLegalHold(ctx, &s3.GetObjectLegalHoldInput{Bucket: bucketName, Key: key, VersionId: versionID}, purgeNoRetry)
		if purgeProviderCode(err) != "NoSuchObjectLockConfiguration" &&
			(err != nil || hold == nil || hold.LegalHold == nil || hold.LegalHold.Status != types.ObjectLockLegalHoldStatusOff) {
			return ErrVersionPurgeBlocked
		}
	}
	return nil
}

func encodeLegacyPhotoPolicy(statements []signatureRecoveryPolicyStatement) (string, error) {
	body, err := json.Marshal(struct {
		Version   string                             `json:"Version"`
		Statement []signatureRecoveryPolicyStatement `json:"Statement"`
	}{"2012-10-17", statements})
	if err != nil || len(body) > 2048 {
		return "", ErrVersionPurgeBlocked
	}
	return string(body), nil
}

func openLegacyPhotoScopedClient(ctx context.Context, base aws.Config, binding LegacyPhotoStorageBinding, role, session, policy string) (*s3.Client, error) {
	roleConfig, err := scopedPrivateMediaRoleConfig(ctx, base, binding.Partition, binding.AccountID, role, session, policy)
	if err != nil {
		return nil, err
	}
	client := s3.NewFromConfig(roleConfig)
	if !validLegacyPhotoClient(client.Options()) {
		return nil, ErrDependency
	}
	return client, nil
}
