// Package mediawriterfence verifies exact, short-lived writer-fence
// attestations issued by a separately operated provider authority.
package mediawriterfence

import (
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	// DispatchMargin must cover the broker's bounded provider request and
	// the database owner's lease safety margin.
	DispatchMargin = 15 * time.Second
	MaxLifetime    = 5 * time.Minute
)

var (
	ErrInvalid      = errors.New("invalid media writer fence input")
	ErrUnavailable  = errors.New("media writer fence file unavailable")
	ErrUnauthorized = errors.New("media writer fence evidence unauthorized")
	ErrReplaced     = errors.New("media writer fence file replaced")
	ErrStale        = errors.New("media writer fence evidence or lease expired")
)

// Scope binds one provider operation to exact independently approved owner,
// checkpoint and reservation facts. The object key is represented only by its hash.
type Scope struct {
	TenantID                string `json:"tenant_id"`
	Country                 string `json:"country"`
	NamespaceID             string `json:"namespace_id"`
	ProviderBindingSHA256   string `json:"provider_binding_sha256"`
	BucketPolicySHA256      string `json:"bucket_policy_sha256"`
	UploadRoleARN           string `json:"upload_role_arn"`
	WorkerRoleARN           string `json:"worker_role_arn"`
	RecoveryRoleARN         string `json:"recovery_role_arn"`
	RestoreID               string `json:"restore_id"`
	SourceCheckpointSHA256  string `json:"source_checkpoint_sha256"`
	SourceInventorySHA256   string `json:"source_inventory_sha256"`
	PendingCheckpointSHA256 string `json:"pending_checkpoint_sha256"`
	ReservationSHA256       string `json:"reservation_sha256"`
	AnchorSHA256            string `json:"anchor_sha256"`
	ObjectKeySHA256         string `json:"object_key_sha256"`
	OriginalPendingSHA256   string `json:"original_pending_sha256"`
	PendingSHA256           string `json:"pending_sha256"`
	DrainSeconds            int    `json:"drain_seconds"`
}

// Attestation is the independent issuer's positive evidence that all earlier
// writes have drained and the exact managed fence and exclusive broker role
// will remain in effect through ExpiresAt. The issuer must also keep
// ambiguous provider requests fenced until it has accounted for them.
type Attestation struct {
	Scope               Scope     `json:"scope"`
	FenceActivatedAt    time.Time `json:"fence_activated_at"`
	DrainedAt           time.Time `json:"drained_at"`
	IssuedAt            time.Time `json:"issued_at"`
	ExpiresAt           time.Time `json:"expires_at"`
	PriorWritersDrained bool      `json:"prior_writers_drained"`
	ConfigurationLocked bool      `json:"configuration_locked"`
}

// Envelope uses exact canonical JSON and a lowercase hex Ed25519 signature.
type Envelope struct {
	Attestation Attestation `json:"attestation"`
	Signature   string      `json:"signature"`
}

var (
	digestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	rolePattern   = regexp.MustCompile(`^arn:(aws|aws-cn|aws-us-gov):iam::([0-9]{12}):role/[A-Za-z0-9_+=,.@/-]{1,512}$`)
)

func canonicalID(value string) bool {
	id, err := uuid.Parse(value)
	return err == nil && id != uuid.Nil && id.String() == value
}

func validDigest(value string) bool {
	return digestPattern.MatchString(value) && strings.Trim(value, "0") != ""
}

func (s Scope) Valid() bool {
	if !canonicalID(s.TenantID) || !canonicalID(s.NamespaceID) || !canonicalID(s.RestoreID) || (s.Country != "IN" && s.Country != "NG") ||
		s.DrainSeconds < 1 || s.DrainSeconds > 86400 || s.SourceCheckpointSHA256 == s.PendingCheckpointSHA256 ||
		s.OriginalPendingSHA256 == s.PendingSHA256 || s.UploadRoleARN == s.WorkerRoleARN || s.UploadRoleARN == s.RecoveryRoleARN ||
		s.WorkerRoleARN == s.RecoveryRoleARN {
		return false
	}
	for _, digest := range []string{s.ProviderBindingSHA256, s.BucketPolicySHA256, s.SourceCheckpointSHA256, s.SourceInventorySHA256, s.PendingCheckpointSHA256,
		s.ReservationSHA256, s.AnchorSHA256, s.ObjectKeySHA256, s.OriginalPendingSHA256, s.PendingSHA256} {
		if !validDigest(digest) {
			return false
		}
	}
	upload := rolePattern.FindStringSubmatch(s.UploadRoleARN)
	worker := rolePattern.FindStringSubmatch(s.WorkerRoleARN)
	recovery := rolePattern.FindStringSubmatch(s.RecoveryRoleARN)
	return len(upload) != 0 && len(worker) != 0 && len(recovery) != 0 &&
		upload[1] == worker[1] && upload[1] == recovery[1] && upload[2] == worker[2] && upload[2] == recovery[2]
}

func utcTime(t time.Time) bool {
	return !t.IsZero() && t.Year() >= 1 && t.Year() <= 9999 && t == t.UTC()
}

func (a Attestation) valid() bool {
	return a.Scope.Valid() && a.PriorWritersDrained && a.ConfigurationLocked &&
		validFenceTimes(a.FenceActivatedAt, a.DrainedAt, a.IssuedAt, a.ExpiresAt, a.Scope.DrainSeconds)
}

func validFenceTimes(activated, drained, issued, expires time.Time, drainSeconds int) bool {
	return utcTime(activated) && utcTime(drained) && utcTime(issued) && utcTime(expires) &&
		drained.Sub(activated) >= time.Duration(drainSeconds)*time.Second && !issued.Before(drained) &&
		expires.Sub(issued) > DispatchMargin && expires.Sub(issued) <= MaxLifetime
}

// SigningBytes defines the exact issuer protocol. The recovery process only
// needs the independently provisioned public verification key.
func (a Attestation) SigningBytes() ([]byte, error) {
	if !a.valid() {
		return nil, ErrInvalid
	}
	body, err := json.Marshal(a)
	if err != nil {
		return nil, ErrInvalid
	}
	return append([]byte("p4u-media-provider-writer-fence-v1\n"), body...), nil
}
