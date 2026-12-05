package carrier

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"
)

const (
	VerifiedProductConsignment     = "VERIFIED_CONSIGNMENT"
	maxConsignmentEvidenceSize     = 4096
	maxConsignmentEvidenceTTL      = 5 * time.Minute
	emptyConsignmentEvidenceDigest = "0000000000000000000000000000000000000000000000000000000000000000"
)

// ConsignmentEvidenceAuthority pins a vendor-specific provider bridge public
// key at startup. The bridge keeps its private key outside the ordering,
// administrative, fulfillment, and delivery callback runtimes.
type ConsignmentEvidenceAuthority struct {
	ID              string
	GenerationID    string
	TenantID        string
	Country         string
	VendorID        string
	VerificationKey ed25519.PublicKey
}

type ConsignmentEvidenceConfig struct {
	Enabled     bool
	Authorities []ConsignmentEvidenceAuthority
}

// ConsignmentEvidencePayload is the normalized, canonical bridge document.
// VERIFIED_CONSIGNMENT asserts that the configured provider confirmed the
// consignment against these exact Product terms. The provider record itself
// stays outside this interface. A blank shipment ID is Ordering's aggregate
// shipment, and has to appear explicitly in the signed document.
type ConsignmentEvidencePayload struct {
	Kind                 string `json:"kind"`
	TenantID             string `json:"tenant_id"`
	Country              string `json:"country"`
	CustomerID           string `json:"customer_id"`
	VendorID             string `json:"vendor_id"`
	OrderID              string `json:"order_id"`
	ShipmentID           string `json:"shipment_id"`
	OrderingRevision     int64  `json:"ordering_revision"`
	AuthorityID          string `json:"authority_id"`
	GenerationID         string `json:"generation_id"`
	ConsignmentReference string `json:"consignment_reference"`
	EvidenceReference    string `json:"evidence_reference"`
	ProviderRecordSHA256 string `json:"provider_record_sha256"`
	IssuedAt             string `json:"issued_at"`
	ExpiresAt            string `json:"expires_at"`
}

func (p ConsignmentEvidencePayload) request() CustodyRequest {
	return CustodyRequest{
		Scope: ShipmentScope{TenantID: p.TenantID, Country: p.Country, CustomerID: p.CustomerID,
			VendorID: p.VendorID, OrderID: p.OrderID, ShipmentID: p.ShipmentID},
		ExpectedRevision: p.OrderingRevision, AuthorityID: p.AuthorityID, GenerationID: p.GenerationID,
		ConsignmentReference: p.ConsignmentReference,
	}
}

type SignedConsignmentEvidence struct {
	AuthorityID  string
	GenerationID string
	Signature    string
	Body         []byte
}

// ConsignmentEvidenceSigningBytes is the exact Ed25519 message. An independent
// bridge signs it after verifying the provider record with its credentials.
func ConsignmentEvidenceSigningBytes(authorityID, generationID string, body []byte) []byte {
	return append([]byte("p4u-carrier-consignment-evidence-v1\n"+authorityID+"\n"+generationID+"\n"), body...)
}

type consignmentEvidenceAuthorityKey struct {
	authorityKey
	tenant, country, vendor string
}

type ConsignmentEvidenceVerifier struct {
	accounts map[consignmentEvidenceAuthorityKey]ConsignmentEvidenceAuthority
	now      func() time.Time
}

func NewConsignmentEvidenceVerifier(config ConsignmentEvidenceConfig, clock func() time.Time) (*ConsignmentEvidenceVerifier, error) {
	if !config.Enabled {
		return &ConsignmentEvidenceVerifier{}, nil
	}
	if len(config.Authorities) == 0 || len(config.Authorities) > 32 {
		return nil, ErrUnavailable
	}
	accounts := make(map[consignmentEvidenceAuthorityKey]ConsignmentEvidenceAuthority, len(config.Authorities))
	keys := make(map[[ed25519.PublicKeySize]byte]bool, len(config.Authorities))
	for _, account := range config.Authorities {
		key := consignmentEvidenceAuthorityKey{
			authorityKey: authorityKey{account.ID, account.GenerationID},
			tenant:       account.TenantID, country: account.Country, vendor: account.VendorID,
		}
		if !referencePattern.MatchString(account.ID) || !validUUID(account.GenerationID) ||
			!validUUID(account.TenantID) || !validCountry(account.Country) || !validUUID(account.VendorID) ||
			len(account.VerificationKey) != ed25519.PublicKeySize || accounts[key].ID != "" {
			return nil, ErrInvalid
		}
		encoded := [ed25519.PublicKeySize]byte(account.VerificationKey)
		if encoded == ([ed25519.PublicKeySize]byte{}) || encoded == ([ed25519.PublicKeySize]byte{1}) || keys[encoded] {
			return nil, ErrInvalid
		}
		account.VerificationKey = bytes.Clone(account.VerificationKey)
		accounts[key] = account
		keys[encoded] = true
	}
	if clock == nil {
		clock = time.Now
	}
	return &ConsignmentEvidenceVerifier{accounts: accounts, now: clock}, nil
}

// ConsignmentEvidenceReceipt is the typed owner-side replay record. It
// contains no provider document, signature, or credential. AttestationSHA256
// hashes the exact canonical signed document, while ProviderRecordSHA256 binds
// the provider record confirmed by the bridge. VerificationKeySHA256 pins
// the exact public key within the configured provider generation.
type ConsignmentEvidenceReceipt struct {
	Request               CustodyRequest
	EvidenceReference     string
	ProviderRecordSHA256  string
	AttestationSHA256     string
	VerificationKeySHA256 string
	IssuedAt              time.Time
	ExpiresAt             time.Time
}

// VerifiedConsignmentEvidence can only be constructed by the verifier. It is
// a short-lived provider observation and supplies no Ordering approval.
type VerifiedConsignmentEvidence struct {
	receipt ConsignmentEvidenceReceipt
	now     func() time.Time
}

func (v *ConsignmentEvidenceVerifier) Verify(expected CustodyRequest, evidence SignedConsignmentEvidence) (VerifiedConsignmentEvidence, error) {
	if v == nil || v.now == nil {
		return VerifiedConsignmentEvidence{}, ErrDisabled
	}
	if !validScope(expected.Scope) || expected.ExpectedRevision < 1 || expected.ExpectedRevision > maxExactInteger ||
		!referencePattern.MatchString(expected.AuthorityID) || !validUUID(expected.GenerationID) ||
		!referencePattern.MatchString(expected.ConsignmentReference) || len(evidence.Body) == 0 || len(evidence.Body) > maxConsignmentEvidenceSize {
		return VerifiedConsignmentEvidence{}, ErrInvalid
	}
	body := bytes.Clone(evidence.Body)
	scope := expected.Scope
	account, ok := v.accounts[consignmentEvidenceAuthorityKey{
		authorityKey: authorityKey{evidence.AuthorityID, evidence.GenerationID},
		tenant:       scope.TenantID, country: scope.Country, vendor: scope.VendorID,
	}]
	if !ok || evidence.AuthorityID != expected.AuthorityID || evidence.GenerationID != expected.GenerationID ||
		len(evidence.Signature) != ed25519.SignatureSize*2 {
		return VerifiedConsignmentEvidence{}, ErrUnauthorized
	}
	signature, err := hex.DecodeString(evidence.Signature)
	if err != nil || evidence.Signature != hex.EncodeToString(signature) ||
		!ed25519.Verify(account.VerificationKey, ConsignmentEvidenceSigningBytes(evidence.AuthorityID, evidence.GenerationID, body), signature) {
		return VerifiedConsignmentEvidence{}, ErrUnauthorized
	}
	var payload ConsignmentEvidencePayload
	if json.Unmarshal(body, &payload) != nil {
		return VerifiedConsignmentEvidence{}, ErrInvalid
	}
	canonical, err := json.Marshal(payload)
	issuedAt, validIssue := canonicalTime(payload.IssuedAt)
	expiresAt, validExpiry := canonicalTime(payload.ExpiresAt)
	if err != nil || !bytes.Equal(body, canonical) || payload.Kind != VerifiedProductConsignment ||
		!referencePattern.MatchString(payload.EvidenceReference) || !digestPattern.MatchString(payload.ProviderRecordSHA256) ||
		payload.ProviderRecordSHA256 == emptyConsignmentEvidenceDigest ||
		!validIssue || !validExpiry || !expiresAt.After(issuedAt) || expiresAt.Sub(issuedAt) > maxConsignmentEvidenceTTL {
		return VerifiedConsignmentEvidence{}, ErrInvalid
	}
	if payload.request() != expected {
		return VerifiedConsignmentEvidence{}, ErrConflict
	}
	now := v.now().UTC().Truncate(time.Microsecond)
	if issuedAt.After(now) || !expiresAt.After(now) {
		return VerifiedConsignmentEvidence{}, ErrUnauthorized
	}
	digest := sha256.Sum256(canonical)
	keyDigest := sha256.Sum256(account.VerificationKey)
	return VerifiedConsignmentEvidence{now: v.now, receipt: ConsignmentEvidenceReceipt{
		Request: expected, EvidenceReference: payload.EvidenceReference, ProviderRecordSHA256: payload.ProviderRecordSHA256,
		AttestationSHA256: hex.EncodeToString(digest[:]), VerificationKeySHA256: hex.EncodeToString(keyDigest[:]),
		IssuedAt: issuedAt, ExpiresAt: expiresAt,
	}}, nil
}

// CheckPrior compares the already verified observation against every owner
// distinct record on any of its uniqueness keys: exact tenant/country/order/shipment/
// revision, authority/generation/consignment, and authority/generation/evidence
// reference. An admission caller must load those records and persist a fresh
// receipt under the same transaction and uniqueness fences. A matching record
// is replayed only during the original signed validity window.
func (v VerifiedConsignmentEvidence) CheckPrior(prior []ConsignmentEvidenceReceipt) (ConsignmentEvidenceReceipt, bool, error) {
	if v.now == nil {
		return ConsignmentEvidenceReceipt{}, false, ErrInvalid
	}
	now := v.now().UTC().Truncate(time.Microsecond)
	if v.receipt.IssuedAt.After(now) || !v.receipt.ExpiresAt.After(now) {
		return ConsignmentEvidenceReceipt{}, false, ErrUnauthorized
	}
	if len(prior) > 3 {
		return ConsignmentEvidenceReceipt{}, false, ErrUnavailable
	}
	if len(prior) == 0 {
		return v.receipt, false, nil
	}
	previous := prior[0]
	if len(prior) != 1 || previous.Request != v.receipt.Request || previous.EvidenceReference != v.receipt.EvidenceReference ||
		previous.ProviderRecordSHA256 != v.receipt.ProviderRecordSHA256 || previous.AttestationSHA256 != v.receipt.AttestationSHA256 ||
		previous.VerificationKeySHA256 != v.receipt.VerificationKeySHA256 ||
		!previous.IssuedAt.Equal(v.receipt.IssuedAt) || !previous.ExpiresAt.Equal(v.receipt.ExpiresAt) {
		return ConsignmentEvidenceReceipt{}, false, ErrConflict
	}
	return v.receipt, true, nil
}
