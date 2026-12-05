package erasurepolicy

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"slices"

	"github.com/google/uuid"
)

const (
	RegisterEvidence               = "REGISTER_ERASURE_EVIDENCE"
	RevokeEvidence                 = "REVOKE_ERASURE_EVIDENCE"
	PublishPolicy                  = "PUBLISH_ERASURE_POLICY"
	RevokePolicy                   = "REVOKE_ERASURE_POLICY"
	PlaceHold                      = "PLACE_ERASURE_HOLD"
	ReleaseHold                    = "RELEASE_ERASURE_HOLD"
	EraseNotificationPreferences   = "ERASE_NOTIFICATION_PREFERENCES"
	EraseSavedAddresses            = "ERASE_SAVED_ADDRESSES"
	ErasePrivateMediaVersions      = "ERASE_PRIVATE_MEDIA_VERSIONS"
	EraseReadyIdentityDocuments    = "ERASE_READY_IDENTITY_DOCUMENT_VERSIONS"
	EraseUnusedDeliverySignatures  = "ERASE_UNUSED_DELIVERY_SIGNATURE_VERSIONS"
	EraseBoundDeliverySignatures   = "ERASE_BOUND_DELIVERY_SIGNATURE_VERSIONS"
	RecoverBoundDeliverySignatures = "RECOVER_BOUND_DELIVERY_SIGNATURE_VERSIONS"
	RecoverBoundDeliveryPhotos     = "RECOVER_BOUND_DELIVERY_PHOTO_VERSIONS"
	ReserveUnusedDeliveryPhoto     = "RESERVE_UNUSED_DELIVERY_PHOTO_TOMBSTONE"
	EraseBoundDeliveryPhotos       = "ERASE_BOUND_DELIVERY_PHOTO_VERSIONS"
	NotificationPreferencesField   = "notification.preferences"
	SavedAddressesField            = "transaction.saved_addresses"
	PrivateMediaField              = "media.private_assets"
	Global                         = "GLOBAL"
	PolicyID                       = "account-erasure"
	CatalogVersion                 = 1
)

var (
	ErrInvalid          = errors.New("invalid erasure registry request")
	ErrForbidden        = errors.New("erasure registry authority is unavailable")
	ErrConflict         = errors.New("erasure registry revision or receipt conflict")
	ErrEvidence         = errors.New("current scope-matched evidence reference is required")
	ErrExecutionBlocked = errors.New("erasure is blocked by current policy, retained data, identity eligibility or an existing receipt")
	ErrJobNotFound      = errors.New("private media erasure job was not found")
	ErrReceiptNotFound  = errors.New("saved address erasure receipt was not found")
)

func IsAction(action string) bool {
	switch action {
	case RegisterEvidence, RevokeEvidence, PublishPolicy, RevokePolicy, PlaceHold, ReleaseHold:
		return true
	default:
		return IsExecutionAction(action)
	}
}

func IsExecutionAction(action string) bool {
	switch action {
	case EraseNotificationPreferences, EraseSavedAddresses, ErasePrivateMediaVersions, EraseReadyIdentityDocuments,
		EraseUnusedDeliverySignatures, EraseBoundDeliverySignatures, RecoverBoundDeliverySignatures, RecoverBoundDeliveryPhotos, ReserveUnusedDeliveryPhoto, EraseBoundDeliveryPhotos:
		return true
	default:
		return false
	}
}

// Countries is the current erasure registry jurisdiction boundary. A new
// jurisdiction requires a reviewed catalog and explicit authority update.
func Countries() []string { return []string{"IN", "NG"} }

type Scope struct {
	TenantID       string
	IssuingCountry string
}

type Authorization struct {
	Scope
	ChangeID    string
	RequestedBy string
	ApprovedBy  string
	Reason      string
}

type Field struct {
	ID                 string   `json:"id"`
	Owner              string   `json:"owner"`
	PhysicalScope      string   `json:"physical_scope"`
	Classification     string   `json:"classification"`
	RequiredChecks     []string `json:"required_checks"`
	AuthorityProtected bool     `json:"authority_protected"`
}

const (
	countryScope = "TENANT_COUNTRY"
	globalScope  = "TENANT_ACCOUNT_GLOBAL"
)

var catalog = []Field{
	{"identity.profile", "identity", globalScope, "CONFIDENTIAL_PII", []string{"ACCOUNT_DELETION", "JURISDICTIONS", "HOLD"}, false},
	{"identity.provider_binding", "identity", globalScope, "RESTRICTED_IDENTITY", []string{"REENTRY_DENY_AUTHORITY", "ACCOUNT_DELETION", "HOLD"}, true},
	{"identity.consents", "identity", globalScope, "AUDIT_EVIDENCE", []string{"CONSENT_EVIDENCE", "JURISDICTIONS", "HOLD"}, true},
	{"identity.session_history", "identity", countryScope, "SECURITY_AUDIT", []string{"SESSION_REVOCATION", "SECURITY_REVIEW", "HOLD"}, false},
	{"notification.preferences", "notification", globalScope, "CONFIDENTIAL_PII", []string{"CONTACTABILITY", "CONSENT_EVIDENCE", "JURISDICTIONS", "HOLD"}, false},
	{"notification.delivery_history", "notification", countryScope, "CONFIDENTIAL_COMMUNICATIONS", []string{"DELIVERY_RECEIPTS", "SECURITY_REVIEW", "HOLD"}, false},
	{"transaction.saved_addresses", "transaction", countryScope, "CONFIDENTIAL_LOCATION", []string{"OPEN_ORDERS", "BOOKING_EVIDENCE", "HOLD"}, false},
	{"transaction.financial_records", "transaction", countryScope, "RESTRICTED_FINANCIAL", []string{"REFUNDS", "PAYOUTS", "DEBT", "RECONCILIATION", "HOLD"}, true},
	{"transaction.delivery_evidence", "transaction", countryScope, "CONFIDENTIAL_LOCATION", []string{"ACTIVE_DELIVERY", "DISPUTES", "HOLD"}, false},
	{"media.private_assets", "media", countryScope, "RESTRICTED_PRIVATE_MEDIA", []string{"OWNER_BINDINGS", "DISPUTES", "OBJECT_VERSIONS", "HOLD"}, false},
	{"messaging.conversations", "messaging", countryScope, "CONFIDENTIAL_COMMUNICATIONS", []string{"PARTICIPANT_RIGHTS", "MODERATION", "HOLD"}, false},
	{"support.cases", "support", countryScope, "CONFIDENTIAL_PII", []string{"OPEN_CASES", "DISPUTES", "HOLD"}, false},
}

func fingerprint(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		panic("erasure registry received non-serializable typed data")
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func CatalogFingerprint() string {
	return fingerprint(struct {
		Version int
		Fields  []Field
	}{CatalogVersion, catalog})
}

func scopeFields(jurisdiction string) []Field {
	wanted := countryScope
	if jurisdiction == Global {
		wanted = globalScope
	}
	result := []Field{}
	for _, field := range catalog {
		if field.PhysicalScope == wanted {
			field.RequiredChecks = slices.Clone(field.RequiredChecks)
			result = append(result, field)
		}
	}
	return result
}

func fieldInScope(id, jurisdiction string) bool {
	for _, field := range scopeFields(jurisdiction) {
		if id == field.ID {
			return true
		}
	}
	return false
}

var (
	opaqueID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)
	digestID = regexp.MustCompile(`^[0-9a-f]{64}$`)
	changeID = regexp.MustCompile(`^change-[0-9a-f]{64}$`)
)

func canonicalUUID(v string) bool {
	id, err := uuid.Parse(v)
	return err == nil && id != uuid.Nil && id.String() == v
}

func (s Scope) valid(jurisdiction string) bool {
	return canonicalUUID(s.TenantID) && slices.Contains(Countries(), s.IssuingCountry) &&
		(jurisdiction == s.IssuingCountry || jurisdiction == Global)
}

type versionInput struct {
	Jurisdiction     string `json:"jurisdiction"`
	ExpectedRevision *int64 `json:"expected_revision"`
}

type Rule struct {
	FieldID       string `json:"field_id"`
	Trigger       string `json:"trigger"`
	Decision      string `json:"decision"`
	RetentionDays *int   `json:"retention_days,omitempty"`
}

type Policy struct {
	CatalogFingerprint string `json:"catalog_fingerprint"`
	EvidenceID         string `json:"evidence_id"`
	Rules              []Rule `json:"rules"`
}

type Evidence struct {
	Reference string `json:"reference"`
	SHA256    string `json:"sha256"`
}

type Hold struct {
	SubjectID  string `json:"subject_id"`
	FieldID    string `json:"field_id"`
	EvidenceID string `json:"evidence_id"`
	ReasonCode string `json:"reason_code"`
}

type operation struct {
	versionInput
	Kind                string
	Policy              *Policy
	Evidence            *Evidence
	Hold                *Hold
	ReleaseEvidenceID   string
	NamespaceID         string
	DescriptorSHA256    string
	RestoreRecovery     *signatureRestoreRecovery
	DeliveryPhoto       *deliveryPhotoInput
	ReservationChangeID string
}

type deliveryPhotoInput struct {
	TaskID                string `json:"task_id"`
	OrderID               string `json:"order_id"`
	CustomerID            string `json:"customer_id"`
	UsedPhotoID           string `json:"used_photo_id"`
	AssetID               string `json:"asset_id"`
	ExpectedAssetRevision int64  `json:"expected_asset_revision"`
}

type boundSignatureInput struct {
	versionInput
	EvidenceID       string `json:"evidence_id"`
	NamespaceID      string `json:"namespace_id"`
	DescriptorSHA256 string `json:"descriptor_sha256"`
}

func (v boundSignatureInput) valid(scope Scope, target string) bool {
	return scope.valid(v.Jurisdiction) && v.Jurisdiction != Global && canonicalUUID(target) &&
		v.ExpectedRevision != nil && *v.ExpectedRevision > 0 && canonicalUUID(v.EvidenceID) &&
		canonicalUUID(v.NamespaceID) && digestID.MatchString(v.DescriptorSHA256)
}

type signatureRestoreRecovery struct {
	RestoreID              string `json:"restore_id"`
	SourceGeneration       int64  `json:"source_generation"`
	SourceCheckpointSHA256 string `json:"source_checkpoint_sha256"`
	SourceInventorySHA256  string `json:"source_inventory_sha256"`
	AssetID                string `json:"asset_id"`
	AnchorSHA256           string `json:"anchor_sha256"`
	PriorPendingSHA256     string `json:"prior_pending_sha256"`
}

const maxExactRecoveryInteger int64 = 1<<53 - 1

func recoveryDigest(value string) bool {
	const zero = "0000000000000000000000000000000000000000000000000000000000000000"
	return value != zero && digestID.MatchString(value)
}

func strictDecode(raw []byte, out any) bool {
	if len(raw) > 16<<10 || len(bytes.TrimSpace(raw)) == 0 || bytes.TrimSpace(raw)[0] != '{' {
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	return decoder.Decode(out) == nil && errors.Is(decoder.Decode(new(any)), io.EOF)
}

func parseOperation(scope Scope, action, target string, raw []byte) (operation, error) {
	var result operation
	switch action {
	case EraseBoundDeliveryPhotos:
		var v struct {
			versionInput
			EvidenceID          string `json:"evidence_id"`
			NamespaceID         string `json:"namespace_id"`
			DescriptorSHA256    string `json:"descriptor_sha256"`
			ReservationChangeID string `json:"reservation_change_id"`
			deliveryPhotoInput
		}
		if !strictDecode(raw, &v) || scope.IssuingCountry != "IN" || !scope.valid(v.Jurisdiction) || v.Jurisdiction != "IN" ||
			!canonicalUUID(target) || v.ExpectedRevision == nil || *v.ExpectedRevision < 1 || *v.ExpectedRevision > maxExactRecoveryInteger ||
			!canonicalUUID(v.EvidenceID) || !canonicalUUID(v.NamespaceID) || !recoveryDigest(v.DescriptorSHA256) || !changeID.MatchString(v.ReservationChangeID) ||
			!canonicalUUID(v.TaskID) || !canonicalUUID(v.OrderID) || !canonicalUUID(v.CustomerID) || !canonicalUUID(v.UsedPhotoID) || !canonicalUUID(v.AssetID) ||
			v.UsedPhotoID == v.AssetID || v.ExpectedAssetRevision != 4 {
			return result, ErrInvalid
		}
		result.versionInput, result.ReleaseEvidenceID = v.versionInput, v.EvidenceID
		result.DeliveryPhoto, result.ReservationChangeID = &v.deliveryPhotoInput, v.ReservationChangeID
		result.NamespaceID, result.DescriptorSHA256 = v.NamespaceID, v.DescriptorSHA256
		return result, nil
	case ReserveUnusedDeliveryPhoto:
		var v struct {
			versionInput
			EvidenceID string `json:"evidence_id"`
			deliveryPhotoInput
		}
		if !strictDecode(raw, &v) || scope.IssuingCountry != "IN" || !scope.valid(v.Jurisdiction) || v.Jurisdiction != "IN" ||
			!canonicalUUID(target) || v.ExpectedRevision == nil || *v.ExpectedRevision < 1 || *v.ExpectedRevision > maxExactRecoveryInteger ||
			!canonicalUUID(v.EvidenceID) || !canonicalUUID(v.TaskID) || !canonicalUUID(v.OrderID) || !canonicalUUID(v.CustomerID) ||
			!canonicalUUID(v.UsedPhotoID) || !canonicalUUID(v.AssetID) || v.UsedPhotoID == v.AssetID || v.ExpectedAssetRevision != 3 {
			return result, ErrInvalid
		}
		result.versionInput, result.ReleaseEvidenceID = v.versionInput, v.EvidenceID
		result.DeliveryPhoto = &v.deliveryPhotoInput
		return result, nil
	case EraseNotificationPreferences, EraseSavedAddresses, ErasePrivateMediaVersions, EraseReadyIdentityDocuments, EraseUnusedDeliverySignatures:
		var v struct {
			versionInput
			EvidenceID string `json:"evidence_id"`
		}
		if !strictDecode(raw, &v) || !scope.valid(v.Jurisdiction) || (action == EraseNotificationPreferences) != (v.Jurisdiction == Global) || !opaqueID.MatchString(target) ||
			v.ExpectedRevision == nil || *v.ExpectedRevision <= 0 || !canonicalUUID(v.EvidenceID) {
			return result, ErrInvalid
		}
		if (action == EraseSavedAddresses || action == EraseUnusedDeliverySignatures) && !canonicalUUID(target) {
			return result, ErrInvalid
		}
		result.versionInput, result.ReleaseEvidenceID = v.versionInput, v.EvidenceID
		return result, nil
	case EraseBoundDeliverySignatures:
		var v boundSignatureInput
		if !strictDecode(raw, &v) || !v.valid(scope, target) {
			return result, ErrInvalid
		}
		result.versionInput, result.ReleaseEvidenceID = v.versionInput, v.EvidenceID
		result.NamespaceID, result.DescriptorSHA256 = v.NamespaceID, v.DescriptorSHA256
		return result, nil
	case RecoverBoundDeliverySignatures, RecoverBoundDeliveryPhotos:
		var v struct {
			boundSignatureInput
			signatureRestoreRecovery
		}
		if !strictDecode(raw, &v) || !v.boundSignatureInput.valid(scope, target) ||
			action == RecoverBoundDeliveryPhotos && (scope.IssuingCountry != "IN" || v.Jurisdiction != "IN") || *v.ExpectedRevision > maxExactRecoveryInteger ||
			v.SourceGeneration < 1 || v.SourceGeneration > maxExactRecoveryInteger || !canonicalUUID(v.RestoreID) || !canonicalUUID(v.AssetID) ||
			!recoveryDigest(v.DescriptorSHA256) || !recoveryDigest(v.SourceCheckpointSHA256) || !recoveryDigest(v.SourceInventorySHA256) ||
			!recoveryDigest(v.AnchorSHA256) || !recoveryDigest(v.PriorPendingSHA256) {
			return result, ErrInvalid
		}
		result.versionInput, result.ReleaseEvidenceID = v.versionInput, v.EvidenceID
		result.NamespaceID, result.DescriptorSHA256 = v.NamespaceID, v.DescriptorSHA256
		result.RestoreRecovery = &v.signatureRestoreRecovery
		return result, nil
	case RegisterEvidence:
		var v struct {
			versionInput
			Evidence
		}
		if !strictDecode(raw, &v) || !canonicalUUID(v.Reference) || !digestID.MatchString(v.SHA256) {
			return result, ErrInvalid
		}
		result.versionInput, result.Kind, result.Evidence = v.versionInput, "EVIDENCE", &v.Evidence
	case PublishPolicy:
		var v struct {
			versionInput
			Policy
		}
		if !strictDecode(raw, &v) || v.CatalogFingerprint != CatalogFingerprint() || !canonicalUUID(v.EvidenceID) || len(v.Rules) == 0 || len(v.Rules) > len(catalog) {
			return result, ErrInvalid
		}
		seen := map[string]bool{}
		for _, r := range v.Rules {
			if !fieldInScope(r.FieldID, v.Jurisdiction) || seen[r.FieldID] || r.Trigger != "EFFECTIVE_ACCOUNT_DELETION" || !validRuleDecision(r, v.Jurisdiction) {
				return result, ErrInvalid
			}
			seen[r.FieldID] = true
		}
		result.versionInput, result.Kind, result.Policy = v.versionInput, "POLICY", &v.Policy
	case PlaceHold:
		var v struct {
			versionInput
			Hold
		}
		if !strictDecode(raw, &v) || !opaqueID.MatchString(v.SubjectID) || (v.FieldID != "*" && !fieldInScope(v.FieldID, v.Jurisdiction)) ||
			!canonicalUUID(v.EvidenceID) || !slices.Contains([]string{"LEGAL_REVIEW", "SECURITY_REVIEW", "FINANCIAL_RECONCILIATION", "OPERATIONS_REVIEW"}, v.ReasonCode) {
			return result, ErrInvalid
		}
		result.versionInput, result.Kind, result.Hold = v.versionInput, "HOLD", &v.Hold
	case ReleaseHold:
		var v struct {
			versionInput
			EvidenceID string `json:"evidence_id"`
		}
		if !strictDecode(raw, &v) || !canonicalUUID(v.EvidenceID) {
			return result, ErrInvalid
		}
		result.versionInput, result.Kind, result.ReleaseEvidenceID = v.versionInput, "HOLD", v.EvidenceID
	case RevokePolicy, RevokeEvidence:
		if !strictDecode(raw, &result.versionInput) {
			return result, ErrInvalid
		}
		result.Kind = "POLICY"
		if action == RevokeEvidence {
			result.Kind = "EVIDENCE"
		}
	default:
		return result, ErrInvalid
	}
	if !scope.valid(result.Jurisdiction) || result.ExpectedRevision == nil || *result.ExpectedRevision < 0 ||
		(result.Kind == "POLICY" && target != PolicyID) || (result.Kind != "POLICY" && !canonicalUUID(target)) {
		return result, ErrInvalid
	}
	switch action {
	case RegisterEvidence, PlaceHold:
		if *result.ExpectedRevision != 0 {
			return result, ErrInvalid
		}
	case RevokePolicy, RevokeEvidence, ReleaseHold:
		if *result.ExpectedRevision == 0 {
			return result, ErrInvalid
		}
	}
	return result, nil
}

func validRuleDecision(r Rule, jurisdiction string) bool {
	switch r.Decision {
	case "RETAIN", "REVIEW":
		return r.RetentionDays == nil
	case "ERASE":
		if jurisdiction == Global {
			return r.FieldID == NotificationPreferencesField && r.RetentionDays == nil
		}
		return (r.FieldID == SavedAddressesField || r.FieldID == PrivateMediaField) && r.RetentionDays != nil && *r.RetentionDays >= 0 && *r.RetentionDays <= 36500
	default:
		return false
	}
}

// Jurisdiction validates the whole operation before asking the admin policy
// guard to decide its exact selected-country or account-global authority.
func Jurisdiction(scope Scope, action, target string, raw []byte) (string, error) {
	v, err := parseOperation(scope, action, target, raw)
	return v.Jurisdiction, err
}
