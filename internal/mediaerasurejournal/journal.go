// Package mediaerasurejournal retains exact private-media erasure receipts
// outside the database and provider namespace they describe.
package mediaerasurejournal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"time"

	"github.com/google/uuid"
)

var (
	ErrInvalid     = errors.New("invalid media erasure journal request")
	ErrUnavailable = errors.New("media erasure journal unavailable")
	ErrIntegrity   = errors.New("media erasure journal integrity check failed")
	ErrConflict    = errors.New("media erasure journal receipt conflicts with retained evidence")

	// ErrNotFound describes one exact lookup on the authenticated mounted
	// journal. It conveys no proof of freshness, completeness or restore safety.
	ErrNotFound = errors.New("exact media erasure journal receipt absent")
)

// Journal preserves the asset anchor across executing approvals. Each approval
// has one PENDING receipt and may have one VERIFIED receipt for that exact
// pending digest. An exact retry returns the originally retained receipt.
type Journal interface {
	AppendPending(context.Context, Pending) (PendingReceipt, error)
	AppendVerified(context.Context, Verified) (VerifiedReceipt, error)
	Read(context.Context, Lookup) (Status, error)
}

type Cohort string

const (
	CohortUnusedDeliverySignature Cohort = "UNUSED_DELIVERY_SIGNATURE"
	CohortUnusedDeliveryPhoto     Cohort = "UNUSED_DELIVERY_PHOTO"
)

type Scope struct {
	TenantID    string `json:"tenant_id"`
	Country     string `json:"country"`
	SubjectID   string `json:"subject_id"`
	AssetID     string `json:"asset_id"`
	NamespaceID string `json:"namespace_id"`
}

// Lookup selects an exact independently approved attempt. ApprovalChangeID
// may match the original request or identify a subsequent reapproval.
type Lookup struct {
	Scope            Scope  `json:"scope"`
	ApprovalChangeID string `json:"approval_change_id"`
}

// Anchor freezes asset identity and provenance across reapprovals. The exact
// original object key is derived from Scope. NamespaceSHA256 identifies the
// reviewed provider namespace descriptor, and ProviderSHA256 identifies the
// original version's authenticated full-object checksum.
type Anchor struct {
	Scope             Scope             `json:"scope"`
	Cohort            Cohort            `json:"cohort"`
	ResourceID        string            `json:"resource_id"`
	OriginalChangeID  string            `json:"original_change_id"`
	RetainedRevision  int64             `json:"retained_revision"`
	TombstoneRevision int64             `json:"tombstone_revision"`
	NamespaceSHA256   string            `json:"namespace_sha256"`
	ProviderVersionID string            `json:"provider_version_id"`
	ProviderSHA256    string            `json:"provider_sha256"`
	LastRetainedAt    time.Time         `json:"last_retained_at"`
	UploadExpiresAt   time.Time         `json:"upload_expires_at"`
	PhotoBundle       PhotoBundleAnchor `json:"photo_bundle,omitzero"`
}

// AnchorDigest hashes the same canonical anchor bytes retained by the
// journal. It stays stable across executing approvals for the exact asset.
func AnchorDigest(anchor Anchor) (string, error) {
	anchor = anchor.normalized()
	if !anchor.valid() {
		return "", ErrInvalid
	}
	data, err := json.Marshal(anchor)
	if err != nil {
		return "", ErrInvalid
	}
	return digest(data), nil
}

// Pending records the exact owner-authorized cutoff before the first provider
// mutation. Read an existing receipt for a retry and use the stricter of its
// cutoff and the fresh owner-authorized cutoff.
type Pending struct {
	Anchor           Anchor    `json:"anchor"`
	ApprovalChangeID string    `json:"approval_change_id"`
	PolicyRevision   int64     `json:"policy_revision"`
	EvidenceID       string    `json:"evidence_id"`
	CatalogSHA256    string    `json:"catalog_sha256"`
	AuthorizedAt     time.Time `json:"authorized_at"`
	CutoffAt         time.Time `json:"cutoff_at"`
}

func (p Pending) Lookup() Lookup {
	return Lookup{Scope: p.Anchor.Scope, ApprovalChangeID: p.ApprovalChangeID}
}

// Verified records an authenticated worker's complete provider observation.
// ProofSHA256 is a digest of that provider observation. It is distinct from
// successful local job completion and says nothing about later object restore.
type Verified struct {
	Lookup        Lookup    `json:"lookup"`
	PendingSHA256 string    `json:"pending_sha256"`
	ObservedAt    time.Time `json:"observed_at"`
	ProofSHA256   string    `json:"proof_sha256"`
}

type PendingReceipt struct {
	Pending Pending `json:"pending"`
	SHA256  string  `json:"sha256"`
}

// Valid checks the canonical receipt digest and authorization fields. Trust
// still requires obtaining the receipt from an independently pinned journal.
func (r PendingReceipt) Valid() bool {
	pending := r.Pending.normalized()
	if !pending.valid() || !validDigest(r.SHA256) {
		return false
	}
	data, err := json.Marshal(pending)
	return err == nil && digest(data) == r.SHA256
}

type VerifiedReceipt struct {
	Verified Verified `json:"verified"`
	SHA256   string   `json:"sha256"`
}

// Valid checks the canonical observation digest. Trust additionally requires
// the independently authenticated journal and protected checkpoint.
func (r VerifiedReceipt) Valid() bool {
	value := r.Verified.normalized()
	if !value.valid() || !validDigest(r.SHA256) {
		return false
	}
	data, err := json.Marshal(value)
	return err == nil && digest(data) == r.SHA256
}

// Status exists only when the pending record and its frozen anchor agree. A
// nil Verified means the exact verified receipt is absent on the current mount.
type Status struct {
	Pending  PendingReceipt   `json:"pending"`
	Verified *VerifiedReceipt `json:"verified,omitempty"`
}

var (
	changeIDFormat = regexp.MustCompile(`^change-[0-9a-f]{64}$`)
	digestFormat   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	versionFormat  = regexp.MustCompile(`^[A-Za-z0-9+._=/-]+$`)
)

func canonicalUUID(value string) bool {
	id, err := uuid.Parse(value)
	return err == nil && id != uuid.Nil && id.String() == value
}

func validDigest(value string) bool {
	const zeroDigest = "0000000000000000000000000000000000000000000000000000000000000000"
	return value != zeroDigest && digestFormat.MatchString(value)
}

func digest(value []byte) string {
	hash := sha256.Sum256(value)
	return hex.EncodeToString(hash[:])
}

func validTime(value time.Time) bool {
	return !value.IsZero() && value.Year() >= 1 && value.Year() <= 9999
}

func (s Scope) valid() bool {
	return canonicalUUID(s.TenantID) && (s.Country == "IN" || s.Country == "NG") &&
		canonicalUUID(s.SubjectID) && canonicalUUID(s.AssetID) && canonicalUUID(s.NamespaceID)
}

func (l Lookup) valid() bool {
	return l.Scope.valid() && changeIDFormat.MatchString(l.ApprovalChangeID)
}

func (a Anchor) normalized() Anchor {
	a.LastRetainedAt = a.LastRetainedAt.UTC()
	a.UploadExpiresAt = a.UploadExpiresAt.UTC()
	return a
}

func (a Anchor) valid() bool {
	common := a.Scope.valid() && canonicalUUID(a.ResourceID) &&
		changeIDFormat.MatchString(a.OriginalChangeID) && a.RetainedRevision == 3 && a.TombstoneRevision == 4 &&
		validDigest(a.NamespaceSHA256) && a.ProviderVersionID != "null" && len(a.ProviderVersionID) <= 1024 &&
		versionFormat.MatchString(a.ProviderVersionID) &&
		validDigest(a.ProviderSHA256) && validTime(a.LastRetainedAt) && validTime(a.UploadExpiresAt)
	if !common {
		return false
	}
	switch a.Cohort {
	case CohortUnusedDeliverySignature:
		return a.PhotoBundle == (PhotoBundleAnchor{})
	case CohortUnusedDeliveryPhoto:
		return a.Scope.Country == "IN" && a.PhotoBundle.valid(a.Scope.AssetID)
	default:
		return false
	}
}

func (p Pending) normalized() Pending {
	p.Anchor = p.Anchor.normalized()
	p.AuthorizedAt = p.AuthorizedAt.UTC()
	p.CutoffAt = p.CutoffAt.UTC()
	return p
}

func (p Pending) valid() bool {
	a := p.Anchor
	return a.valid() && changeIDFormat.MatchString(p.ApprovalChangeID) &&
		p.PolicyRevision > 0 && canonicalUUID(p.EvidenceID) && validDigest(p.CatalogSHA256) &&
		validTime(p.AuthorizedAt) && validTime(p.CutoffAt) && !p.CutoffAt.After(p.AuthorizedAt) &&
		!a.LastRetainedAt.After(p.CutoffAt) && !a.UploadExpiresAt.After(p.AuthorizedAt)
}

func (v Verified) normalized() Verified {
	v.ObservedAt = v.ObservedAt.UTC()
	return v
}

func (v Verified) valid() bool {
	return v.Lookup.valid() && validDigest(v.PendingSHA256) && validTime(v.ObservedAt) && validDigest(v.ProofSHA256)
}

func (v Verified) matches(p PendingReceipt) bool {
	return v.Lookup == p.Pending.Lookup() && v.PendingSHA256 == p.SHA256 && !v.ObservedAt.Before(p.Pending.AuthorizedAt)
}
