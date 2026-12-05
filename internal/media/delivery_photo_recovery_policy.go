package media

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

const photoRecoveryReadSession = "planext4u-photo-recovery-read"

// S3PhotoBundleRecoveryConfig selects a separate, managed recovery policy.
// Binding.Fingerprint is unchanged, preserving installed upload provenance.
// The declared fence is checked against both live bucket policies. Independently
// held writer/drain authority is additionally required for every recovery call.
type S3PhotoBundleRecoveryConfig struct {
	Binding               DeliveryPhotoStorageBinding
	RecoveryRoleARN       string
	RecoveryWritersFenced bool
}

func (cfg S3PhotoBundleRecoveryConfig) valid() bool {
	_, err := cfg.Binding.Fingerprint()
	return err == nil && cfg.RecoveryWritersFenced && cfg.Binding.validRole(cfg.RecoveryRoleARN) &&
		cfg.RecoveryRoleARN != cfg.Binding.UploadRoleARN && cfg.RecoveryRoleARN != cfg.Binding.ProcessorRoleARN && cfg.RecoveryRoleARN != cfg.Binding.ErasureRoleARN
}

// DeliveryPhotoRecoveryBucketPolicies returns deny policies, not grants. The
// recovery role is the sole writer to either bucket; ordinary profiles must not
// be admitted while these policies are installed. Provisioning stays external.
func DeliveryPhotoRecoveryBucketPolicies(cfg S3PhotoBundleRecoveryConfig) (map[string][]byte, error) {
	if !cfg.valid() {
		return nil, ErrInvalidRequest
	}
	b := cfg.Binding
	policies := make(map[string][]byte, 2)
	for _, part := range []struct{ kind, bucket, writer string }{
		{"ORIGINAL", b.OriginalBucket, b.UploadRoleARN}, {"PROCESSED", b.ProcessedBucket, b.ProcessorRoleARN},
	} {
		policy, err := S3PrivateBarrierBucketPolicy(S3PrivateBarrierConfig{Bucket: part.bucket, TenantID: b.TenantID,
			UploadRoleARN: part.writer, WorkerRoleARN: b.ErasureRoleARN, RecoveryRoleARN: cfg.RecoveryRoleARN, RecoveryWritersFenced: true})
		if err != nil {
			return nil, err
		}
		policies[part.kind] = policy
	}
	return policies, nil
}

// PhotoBundleRecoveryPolicyFingerprint binds both exact recovery policies and
// the immutable storage descriptor. It is distinct from the storage fingerprint.
func PhotoBundleRecoveryPolicyFingerprint(cfg S3PhotoBundleRecoveryConfig) (string, error) {
	policies, err := DeliveryPhotoRecoveryBucketPolicies(cfg)
	if err != nil {
		return "", err
	}
	fingerprint, _ := cfg.Binding.Fingerprint()
	encoded, err := json.Marshal(map[string]json.RawMessage{"ORIGINAL": policies["ORIGINAL"], "PROCESSED": policies["PROCESSED"]})
	if err != nil {
		return "", ErrInvalidRequest
	}
	sum := sha256.Sum256(append([]byte("P4U_DELIVERY_PHOTO_RECOVERY_POLICY_V1\n"+fingerprint+"\n"), encoded...))
	return hex.EncodeToString(sum[:]), nil
}

// S3PhotoBundleRecoveryVerifier explicitly selects the fenced recovery profile.
// Ordinary NewS3DeliveryPhotoRestoreVerifier continues to require ordinary
// policies. Neither verifier grants mutation or owner-release authority.
type S3PhotoBundleRecoveryVerifier struct {
	verifier *S3DeliveryPhotoRestoreVerifier
}

func NewS3PhotoBundleRecoveryVerifier(ctx context.Context, base aws.Config, cfg S3PhotoBundleRecoveryConfig,
	readRoleARN string, sealKey []byte, clock func() time.Time) (*S3PhotoBundleRecoveryVerifier, error) {
	if len(sealKey) < 32 || len(sealKey) > 64 {
		return nil, ErrInvalidRequest
	}
	provider, err := newPhotoRecoveryReadProvider(ctx, base, cfg, readRoleARN, clock)
	if err != nil {
		return nil, err
	}
	return &S3PhotoBundleRecoveryVerifier{verifier: &S3DeliveryPhotoRestoreVerifier{provider: provider, sealKey: append([]byte(nil), sealKey...)}}, nil
}

func newPhotoRecoveryReadProvider(ctx context.Context, base aws.Config, cfg S3PhotoBundleRecoveryConfig,
	readRoleARN string, clock func() time.Time) (*deliveryPhotoProvider, error) {
	if ctx == nil || !cfg.valid() || !cfg.Binding.validRole(readRoleARN) ||
		readRoleARN == cfg.RecoveryRoleARN || readRoleARN == cfg.Binding.UploadRoleARN || readRoleARN == cfg.Binding.ProcessorRoleARN || readRoleARN == cfg.Binding.ErasureRoleARN {
		return nil, ErrInvalidRequest
	}
	policies, err := DeliveryPhotoRecoveryBucketPolicies(cfg)
	if err != nil {
		return nil, err
	}
	return newDeliveryPhotoProviderWithPolicies(ctx, base, cfg.Binding, readRoleARN, photoRecoveryReadSession, policies, clock)
}

func (v *S3PhotoBundleRecoveryVerifier) VerifyPendingPhotoBundleRestore(ctx context.Context, receipt mediaerasurejournal.PendingReceipt) (mediaerasurejournal.Verified, error) {
	if v == nil || v.verifier == nil {
		return mediaerasurejournal.Verified{}, ErrInvalidRequest
	}
	return v.verifier.VerifyPendingPhotoBundleRestore(ctx, receipt)
}

func (v *S3PhotoBundleRecoveryVerifier) VerifyPhotoBundleRestore(ctx context.Context, status mediaerasurejournal.Status) (string, time.Time, error) {
	if v == nil || v.verifier == nil {
		return "", time.Time{}, ErrInvalidRequest
	}
	return v.verifier.VerifyPhotoBundleRestore(ctx, status)
}
