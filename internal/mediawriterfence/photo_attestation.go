package mediawriterfence

import (
	"encoding/json"
	"time"
)

const PhotoRecoveryCohort = "UNUSED_DELIVERY_PHOTO"

// PhotoScope binds both photo keys and all four distinct writers. The embedded
// Scope's ObjectKeySHA256 identifies the original key and WorkerRoleARN identifies
// the ordinary erasure worker. Its provider binding and policy fingerprints cover
// both dedicated buckets. This is a separate protocol from signature recovery.
type PhotoScope struct {
	Scope
	Cohort                   string `json:"cohort"`
	ProcessorRoleARN         string `json:"processor_role_arn"`
	ProcessedObjectKeySHA256 string `json:"processed_object_key_sha256"`
}

func (s PhotoScope) Valid() bool {
	if !s.Scope.Valid() || s.Country != "IN" || s.Cohort != PhotoRecoveryCohort ||
		!validDigest(s.ProcessedObjectKeySHA256) || s.ProcessedObjectKeySHA256 == s.ObjectKeySHA256 ||
		s.ProcessorRoleARN == s.UploadRoleARN || s.ProcessorRoleARN == s.WorkerRoleARN || s.ProcessorRoleARN == s.RecoveryRoleARN {
		return false
	}
	upload := rolePattern.FindStringSubmatch(s.UploadRoleARN)
	processor := rolePattern.FindStringSubmatch(s.ProcessorRoleARN)
	return len(processor) != 0 && upload[1] == processor[1] && upload[2] == processor[2]
}

// PhotoAttestation is the independent issuer's evidence that both buckets are
// fenced, all four earlier writers are drained and ambiguous requests will stay
// fenced until accounted for. The broker cannot issue this evidence itself.
type PhotoAttestation struct {
	Scope               PhotoScope `json:"scope"`
	FenceActivatedAt    time.Time  `json:"fence_activated_at"`
	DrainedAt           time.Time  `json:"drained_at"`
	IssuedAt            time.Time  `json:"issued_at"`
	ExpiresAt           time.Time  `json:"expires_at"`
	PriorWritersDrained bool       `json:"prior_writers_drained"`
	ConfigurationLocked bool       `json:"configuration_locked"`
}

func (a PhotoAttestation) valid() bool {
	return a.Scope.Valid() && (Attestation{Scope: a.Scope.Scope, FenceActivatedAt: a.FenceActivatedAt,
		DrainedAt: a.DrainedAt, IssuedAt: a.IssuedAt, ExpiresAt: a.ExpiresAt,
		PriorWritersDrained: a.PriorWritersDrained, ConfigurationLocked: a.ConfigurationLocked}).valid()
}

// SigningBytes defines the photo-only canonical issuer protocol. Legacy
// signature Scope, Attestation and their signing bytes remain unchanged.
func (a PhotoAttestation) SigningBytes() ([]byte, error) {
	if !a.valid() {
		return nil, ErrInvalid
	}
	body, err := json.Marshal(a)
	if err != nil {
		return nil, ErrInvalid
	}
	return append([]byte("p4u-media-photo-provider-writer-fence-v1\n"), body...), nil
}

type PhotoEnvelope struct {
	Attestation PhotoAttestation `json:"attestation"`
	Signature   string           `json:"signature"`
}
