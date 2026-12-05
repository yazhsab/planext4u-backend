package media

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"testing"
)

func TestSignatureOriginalRecoveryPolicyFingerprintBindsFencedProviderPolicy(t *testing.T) {
	_, cfg, _ := signatureOriginalFixture(t)
	if _, err := SignatureOriginalRecoveryPolicyFingerprint(cfg); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("ordinary policy was accepted as a recovery fence: %v", err)
	}
	cfg.RecoveryRoleARN = "arn:aws:iam::123456789012:role/synthetic-recovery"
	cfg.RecoveryWritersFenced = true
	policy, err := signatureOriginalBucketPolicy(cfg)
	if err != nil {
		t.Fatal(err)
	}
	want := sha256.Sum256(policy)
	got, err := SignatureOriginalRecoveryPolicyFingerprint(cfg)
	if err != nil || got != hex.EncodeToString(want[:]) {
		t.Fatalf("fingerprint did not identify exact canonical policy: %v", err)
	}
	cfg.RecoveryRoleARN += "-different"
	changed, err := SignatureOriginalRecoveryPolicyFingerprint(cfg)
	if err != nil || changed == got {
		t.Fatalf("different recovery role did not change policy fingerprint: %v", err)
	}
}
