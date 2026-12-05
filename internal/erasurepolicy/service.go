package erasurepolicy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Service struct {
	pool                            *pgxpool.Pool
	notificationPreferencesEnabled  bool
	savedAddressesEnabled           bool
	privateMediaEnabled             bool
	readyIdentityDocumentsEnabled   bool
	unusedDeliverySignaturesEnabled bool
	boundDeliverySignaturesEnabled  bool
	boundSignatureRecoveryEnabled   bool
	unusedDeliveryPhotoEnabled      bool
	boundDeliveryPhotosEnabled      bool
	boundPhotoRecoveryEnabled       bool
}

// SetUnusedDeliveryPhotoTombstoneEnabled enables only the logical reservation.
// It never enables a storage worker or certifies physical erasure.
func (s *Service) SetUnusedDeliveryPhotoTombstoneEnabled(enabled bool) {
	s.unusedDeliveryPhotoEnabled = enabled
}

// SetBoundDeliveryPhotoErasureEnabled enables independently approved physical jobs.
// It does not start a worker or bypass photo restore admission.
func (s *Service) SetBoundDeliveryPhotoErasureEnabled(enabled bool) {
	s.boundDeliveryPhotosEnabled = enabled
}

func (s *Service) SetBoundDeliveryPhotoRestoreRecoveryEnabled(enabled bool) {
	s.boundPhotoRecoveryEnabled = enabled
}

// SetNotificationPreferenceErasureEnabled is startup configuration only.
func (s *Service) SetNotificationPreferenceErasureEnabled(enabled bool) {
	s.notificationPreferencesEnabled = enabled
}

func (s *Service) SetCountryErasureEnabled(savedAddresses, privateMedia bool) {
	s.savedAddressesEnabled, s.privateMediaEnabled = savedAddresses, privateMedia
}

func (s *Service) SetReadyIdentityDocumentErasureEnabled(enabled bool) {
	s.readyIdentityDocumentsEnabled = enabled
}

func (s *Service) SetUnusedDeliverySignatureErasureEnabled(enabled bool) {
	s.unusedDeliverySignaturesEnabled = enabled
}

func (s *Service) SetBoundDeliverySignatureErasureEnabled(enabled bool) {
	s.boundDeliverySignaturesEnabled = enabled
}

func (s *Service) SetBoundDeliverySignatureRestoreRecoveryEnabled(enabled bool) {
	s.boundSignatureRecoveryEnabled = enabled
}

// Guard must evaluate the live administrator policy on the supplied transaction.
// Implementations must not borrow a separate connection.
type Guard func(context.Context, pgx.Tx) error
type MutationGuard func(context.Context, pgx.Tx, string) error

func NewService(pool *pgxpool.Pool) (*Service, error) {
	if pool == nil {
		return nil, ErrInvalid
	}
	return &Service{pool: pool}, nil
}

func (s *Service) Ready(ctx context.Context) error {
	if (s.readyIdentityDocumentsEnabled || s.unusedDeliverySignaturesEnabled || s.boundDeliverySignaturesEnabled || s.boundSignatureRecoveryEnabled || s.unusedDeliveryPhotoEnabled || s.boundDeliveryPhotosEnabled || s.boundPhotoRecoveryEnabled) && !s.privateMediaEnabled {
		return ErrInvalid
	}
	var ok bool
	err := s.pool.QueryRow(ctx, `SELECT
		has_table_privilege(current_user,'configuration.erasure_registry_versions','SELECT') AND
		has_table_privilege(current_user,'configuration.erasure_registry_versions','INSERT') AND
		has_table_privilege(current_user,'configuration.erasure_registry_heads','SELECT') AND
		has_table_privilege(current_user,'configuration.erasure_registry_heads','INSERT') AND
		has_column_privilege(current_user,'configuration.erasure_registry_heads','revision','UPDATE') AND
		NOT has_table_privilege(current_user,'configuration.erasure_registry_versions','UPDATE,DELETE,TRUNCATE') AND
		NOT has_table_privilege(current_user,'configuration.erasure_registry_heads','UPDATE,DELETE,TRUNCATE')`).Scan(&ok)
	if err != nil {
		return err
	}
	if !ok {
		return ErrForbidden
	}
	if s.notificationPreferencesEnabled {
		if err := s.pool.QueryRow(ctx, `SELECT has_function_privilege(current_user,'notification.execute_india_preference_erasure(uuid,text,text,bigint,uuid,text)','EXECUTE') AND notification.india_preference_erasure_ready()`).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return ErrForbidden
		}
	}
	for _, owner := range []struct {
		enabled   bool
		signature string
	}{
		{s.savedAddressesEnabled, "commerce.execute_saved_address_erasure(uuid,text,text,text,bigint,uuid,text)"},
		{s.savedAddressesEnabled, "commerce.saved_address_erasure_status(uuid,text,text)"},
		{s.privateMediaEnabled, "media.enqueue_private_media_erasure(uuid,text,text,text,bigint,uuid,text)"},
		{s.readyIdentityDocumentsEnabled, "media.enqueue_private_media_erasure_v11(uuid,text,text,text,bigint,uuid,text)"},
		{s.privateMediaEnabled, "media.private_media_erasure_status(uuid,text,text)"},
		{s.unusedDeliverySignaturesEnabled, "media.enqueue_unused_delivery_signature_erasure(uuid,text,text,text,bigint,uuid,text)"},
		{s.unusedDeliverySignaturesEnabled, "media.unused_delivery_signature_erasure_status(uuid,text,text)"},
		{s.boundDeliverySignaturesEnabled, "media.enqueue_bound_delivery_signature_erasure(uuid,text,text,text,bigint,uuid,text,uuid,text)"},
		{s.boundDeliverySignaturesEnabled, "media.bound_delivery_signature_erasure_status(uuid,text,text)"},
		{s.boundSignatureRecoveryEnabled, "media.enqueue_bound_delivery_signature_restore_recovery(uuid,text,text,text,bigint,uuid,text,uuid,text,uuid,bigint,text,text,uuid,text,text)"},
		{s.boundSignatureRecoveryEnabled, "media.bound_delivery_signature_restore_recovery_status(uuid,text,text)"},
		{s.unusedDeliveryPhotoEnabled, "media.execute_unused_delivery_photo_tombstone(uuid,text,uuid,text,bigint,uuid,text,uuid,uuid,uuid,uuid,uuid,bigint)"},
		{s.unusedDeliveryPhotoEnabled, "media.unused_delivery_photo_tombstone_status(uuid,text,text)"},
		{s.unusedDeliveryPhotoEnabled, "media.unused_delivery_photo_tombstone_ready()"},
		{s.boundDeliveryPhotosEnabled, "media.enqueue_bound_delivery_photo_erasure(uuid,text,text,text,bigint,uuid,text,uuid,text,uuid,uuid,uuid,uuid,uuid,bigint,text)"},
		{s.boundDeliveryPhotosEnabled, "media.bound_delivery_photo_erasure_status(uuid,text,text)"},
		{s.boundDeliveryPhotosEnabled, "media.bound_delivery_photo_erasure_ready(uuid,text,uuid,text)"},
		{s.boundDeliveryPhotosEnabled, "media.bound_delivery_photo_restore_guards_ready()"},
		{s.boundPhotoRecoveryEnabled, "media.enqueue_bound_delivery_photo_restore_recovery(uuid,text,text,text,bigint,uuid,text,uuid,text,uuid,bigint,text,text,uuid,text,text)"},
		{s.boundPhotoRecoveryEnabled, "media.bound_delivery_photo_restore_recovery_status(uuid,text,text)"},
		{s.boundPhotoRecoveryEnabled, "media.bound_photo_restore_recovery_ready()"},
	} {
		if !owner.enabled {
			continue
		}
		if err := s.pool.QueryRow(ctx, `SELECT has_function_privilege(current_user,$1,'EXECUTE')`, owner.signature).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return ErrForbidden
		}
	}
	if s.savedAddressesEnabled {
		if err := s.pool.QueryRow(ctx, `SELECT commerce.saved_address_erasure_ready()`).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return ErrForbidden
		}
	}
	if s.boundDeliveryPhotosEnabled {
		if err := s.pool.QueryRow(ctx, `SELECT media.bound_delivery_photo_restore_guards_ready()`).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return ErrForbidden
		}
	}
	if s.boundPhotoRecoveryEnabled {
		if err := s.pool.QueryRow(ctx, `SELECT media.bound_photo_restore_recovery_ready()`).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return ErrForbidden
		}
	}
	if s.unusedDeliveryPhotoEnabled {
		if err := s.pool.QueryRow(ctx, `SELECT media.unused_delivery_photo_tombstone_ready()`).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return ErrForbidden
		}
	}
	return nil
}

func registryLock(ctx context.Context, tx pgx.Tx, tenant string, write bool) error {
	query := `SELECT pg_advisory_xact_lock_shared(hashtextextended($1,0))`
	if write {
		query = `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`
	}
	// A global hold can affect both countries. One tenant lock serializes
	// registry mutations with previews without taking any source-owner lock.
	_, err := tx.Exec(ctx, query, "erasure-registry:"+tenant)
	return err
}

type version struct {
	Revision   int64
	Active     bool
	SubjectID  string
	FieldID    string
	EvidenceID string
	Terms      json.RawMessage
}

func current(ctx context.Context, tx pgx.Tx, tenant, jurisdiction, kind, entity string) (version, error) {
	var v version
	err := tx.QueryRow(ctx, `
		SELECT v.revision,v.active,v.subject_id,v.field_id,v.evidence_id,v.terms
		FROM configuration.erasure_registry_heads h
		JOIN configuration.erasure_registry_versions v USING (tenant_id,jurisdiction,kind,entity_id,revision)
		WHERE h.tenant_id=$1 AND h.jurisdiction=$2 AND h.kind=$3 AND h.entity_id=$4`,
		tenant, jurisdiction, kind, entity).Scan(&v.Revision, &v.Active, &v.SubjectID, &v.FieldID, &v.EvidenceID, &v.Terms)
	if errors.Is(err, pgx.ErrNoRows) {
		err = nil
	}
	return v, err
}

func requireEvidence(ctx context.Context, tx pgx.Tx, tenant, jurisdiction, id string) error {
	v, err := current(ctx, tx, tenant, jurisdiction, "EVIDENCE", id)
	if err != nil {
		return err
	}
	if !v.Active {
		return ErrEvidence
	}
	return nil
}

// Apply records independently approved metadata or calls a separately enabled owner.
func (s *Service) Apply(ctx context.Context, a Authorization, action, target string, raw []byte, guard MutationGuard, finalize Guard) error {
	if guard == nil || finalize == nil || !opaqueID.MatchString(a.ChangeID) || !opaqueID.MatchString(a.RequestedBy) ||
		!opaqueID.MatchString(a.ApprovedBy) || a.RequestedBy == a.ApprovedBy || len(a.Reason) < 8 || len(a.Reason) > 500 {
		return ErrForbidden
	}
	if !a.Scope.valid(a.IssuingCountry) || !IsAction(action) || !opaqueID.MatchString(target) || len(raw) > 16<<10 || !json.Valid(raw) {
		return ErrInvalid
	}
	fp := fingerprint(struct {
		Authority      Authorization
		Action, Target string
		Input          json.RawMessage
	}{a, action, target, raw})
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = registryLock(ctx, tx, a.TenantID, true); err != nil {
		return err
	}
	if IsExecutionAction(action) {
		if err := s.executeOwner(ctx, tx, a, action, target, raw, guard, finalize); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	var original string
	err = tx.QueryRow(ctx, `SELECT fingerprint FROM configuration.erasure_registry_versions WHERE change_id=$1`, a.ChangeID).Scan(&original)
	if err == nil {
		if original != fp {
			return ErrConflict
		}
		// A previous owner commit followed by an adminops acknowledgement
		// loss must never republish or re-place a subsequently changed record.
		return nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	cmd, err := parseOperation(a.Scope, action, target, raw)
	if err != nil {
		return err
	}
	if err = guard(ctx, tx, cmd.Jurisdiction); err != nil {
		return err
	}
	prior, err := current(ctx, tx, a.TenantID, cmd.Jurisdiction, cmd.Kind, target)
	if err != nil {
		return err
	}
	if prior.Revision != *cmd.ExpectedRevision || prior.Revision == math.MaxInt64 {
		return ErrConflict
	}
	next := prior
	next.Revision++
	switch action {
	case RegisterEvidence:
		next.Active = true
		next.Terms, err = json.Marshal(cmd.Evidence)
	case PublishPolicy:
		next.Active = true
		next.EvidenceID = cmd.Policy.EvidenceID
		next.Terms, err = json.Marshal(cmd.Policy)
	case PlaceHold:
		next.Active, next.SubjectID, next.FieldID, next.EvidenceID = true, cmd.Hold.SubjectID, cmd.Hold.FieldID, cmd.Hold.EvidenceID
		next.Terms, err = json.Marshal(cmd.Hold)
	case ReleaseHold, RevokePolicy, RevokeEvidence:
		if !prior.Active {
			return ErrConflict
		}
		next.Active = false
		if action == ReleaseHold {
			// Keep the original placement details in the old version. The
			// release has its own evidence receipt and cannot auto-expire.
			if cmd.ReleaseEvidenceID == prior.EvidenceID {
				return ErrEvidence
			}
			next.EvidenceID = cmd.ReleaseEvidenceID
			next.Terms = json.RawMessage(`{}`)
		}
	}
	if err != nil {
		return err
	}
	if action == PlaceHold || action == ReleaseHold || action == PublishPolicy {
		if err = requireEvidence(ctx, tx, a.TenantID, cmd.Jurisdiction, next.EvidenceID); err != nil {
			return err
		}
	}
	if err = guard(ctx, tx, cmd.Jurisdiction); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO configuration.erasure_registry_versions
		(tenant_id,jurisdiction,kind,entity_id,revision,active,subject_id,field_id,evidence_id,terms,change_id,fingerprint,action,issuing_country,requested_by,approved_by,created_at)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,clock_timestamp())`,
		a.TenantID, cmd.Jurisdiction, cmd.Kind, target, next.Revision, next.Active, next.SubjectID, next.FieldID, next.EvidenceID,
		next.Terms, a.ChangeID, fp, action, a.IssuingCountry, a.RequestedBy, a.ApprovedBy)
	if err != nil {
		return err
	}
	if prior.Revision == 0 {
		_, err = tx.Exec(ctx, `INSERT INTO configuration.erasure_registry_heads
			(tenant_id,jurisdiction,kind,entity_id,revision) VALUES($1,$2,$3,$4,$5)`,
			a.TenantID, cmd.Jurisdiction, cmd.Kind, target, next.Revision)
	} else {
		tag, updateErr := tx.Exec(ctx, `UPDATE configuration.erasure_registry_heads SET revision=$5
			WHERE tenant_id=$1 AND jurisdiction=$2 AND kind=$3 AND entity_id=$4 AND revision=$6`,
			a.TenantID, cmd.Jurisdiction, cmd.Kind, target, next.Revision, prior.Revision)
		err = updateErr
		if err == nil && tag.RowsAffected() != 1 {
			return ErrConflict
		}
	}
	if err != nil {
		return err
	}
	if err = finalize(ctx, tx); err != nil {
		return err
	}
	if err = guard(ctx, tx, cmd.Jurisdiction); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Service) executeOwner(ctx context.Context, tx pgx.Tx, a Authorization, action, target string, raw []byte, guard MutationGuard, finalize Guard) error {
	var enabled bool
	var statement, expected string
	switch action {
	case EraseNotificationPreferences:
		enabled, expected = s.notificationPreferencesEnabled, "ERASED"
		statement = `SELECT notification.execute_india_preference_erasure($1,$2,$3,$4,$5,$6)`
	case EraseSavedAddresses:
		enabled, expected = s.savedAddressesEnabled, "ERASED"
		statement = `SELECT commerce.execute_saved_address_erasure($1,$2,$3,$4,$5,$6,$7)`
	case ErasePrivateMediaVersions:
		enabled, expected = s.privateMediaEnabled, "QUEUED"
		statement = `SELECT media.enqueue_private_media_erasure($1,$2,$3,$4,$5,$6,$7)`
	case EraseReadyIdentityDocuments:
		enabled, expected = s.privateMediaEnabled && s.readyIdentityDocumentsEnabled, "QUEUED"
		statement = `SELECT media.enqueue_private_media_erasure_v11($1,$2,$3,$4,$5,$6,$7)`
	case EraseUnusedDeliverySignatures:
		enabled, expected = s.privateMediaEnabled && s.unusedDeliverySignaturesEnabled, "QUEUED"
		statement = `SELECT media.enqueue_unused_delivery_signature_erasure($1,$2,$3,$4,$5,$6,$7)`
	case EraseBoundDeliverySignatures:
		enabled, expected = s.privateMediaEnabled && s.boundDeliverySignaturesEnabled, "QUEUED"
		statement = `SELECT media.enqueue_bound_delivery_signature_erasure($1,$2,$3,$4,$5,$6,$7,$8,$9)`
	case RecoverBoundDeliverySignatures:
		enabled, expected = s.privateMediaEnabled && s.boundSignatureRecoveryEnabled, "PREPARED"
		statement = `SELECT media.enqueue_bound_delivery_signature_restore_recovery($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)`
	case RecoverBoundDeliveryPhotos:
		enabled, expected = s.privateMediaEnabled && s.boundPhotoRecoveryEnabled, "PREPARED"
		statement = `SELECT media.enqueue_bound_delivery_photo_restore_recovery($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)`
	case EraseBoundDeliveryPhotos:
		enabled, expected = s.privateMediaEnabled && s.boundDeliveryPhotosEnabled, "QUEUED"
		statement = `SELECT media.enqueue_bound_delivery_photo_erasure($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)`
	case ReserveUnusedDeliveryPhoto:
		enabled, expected = s.privateMediaEnabled && s.unusedDeliveryPhotoEnabled, "PROVIDER_PROOF_REQUIRED"
		statement = `SELECT media.execute_unused_delivery_photo_tombstone($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`
	}
	if !enabled {
		return ErrForbidden
	}
	cmd, err := parseOperation(a.Scope, action, target, raw)
	if err != nil {
		return err
	}
	if err = guard(ctx, tx, cmd.Jurisdiction); err != nil {
		return err
	}
	// Owners verify the approval and its audit event in this transaction.
	if err = finalize(ctx, tx); err != nil {
		return err
	}
	args := []any{a.TenantID, target, a.ChangeID, *cmd.ExpectedRevision, cmd.ReleaseEvidenceID, CatalogFingerprint()}
	if cmd.Jurisdiction != Global {
		args = append([]any{a.TenantID, cmd.Jurisdiction}, args[1:]...)
	}
	if cmd.NamespaceID != "" {
		args = append(args, cmd.NamespaceID, cmd.DescriptorSHA256)
	}
	if recovery := cmd.RestoreRecovery; recovery != nil {
		args = append(args, recovery.RestoreID, recovery.SourceGeneration, recovery.SourceCheckpointSHA256,
			recovery.SourceInventorySHA256, recovery.AssetID, recovery.AnchorSHA256, recovery.PriorPendingSHA256)
	}
	if photo := cmd.DeliveryPhoto; photo != nil {
		args = append(args, photo.TaskID, photo.OrderID, photo.CustomerID, photo.UsedPhotoID, photo.AssetID, photo.ExpectedAssetRevision)
	}
	if cmd.ReservationChangeID != "" {
		args = append(args, cmd.ReservationChangeID)
	}
	var outcome string
	if err = tx.QueryRow(ctx, statement, args...).Scan(&outcome); err != nil {
		return err
	}
	if outcome != expected && !(action == EraseSavedAddresses && outcome == savedAddressHistoryRetained) {
		return ErrExecutionBlocked
	}
	return guard(ctx, tx, cmd.Jurisdiction)
}

type Workspace struct {
	Jurisdiction                          string  `json:"jurisdiction"`
	CatalogVersion                        int     `json:"catalog_version"`
	CatalogFingerprint                    string  `json:"catalog_fingerprint"`
	Fields                                []Field `json:"fields"`
	Revision                              int64   `json:"revision"`
	PolicyActive                          bool    `json:"policy_active"`
	EvidenceCurrent                       bool    `json:"evidence_reference_current"`
	Policy                                *Policy `json:"policy,omitempty"`
	ExecutionEnabled                      bool    `json:"execution_enabled"`
	NotificationPreferenceErasureEnabled  bool    `json:"notification_preference_erasure_enabled,omitempty"`
	SavedAddressErasureEnabled            bool    `json:"saved_address_erasure_enabled,omitempty"`
	PrivateMediaErasureEnabled            bool    `json:"private_media_erasure_enabled,omitempty"`
	ReadyIdentityDocumentErasureEnabled   bool    `json:"ready_identity_document_erasure_enabled,omitempty"`
	UnusedDeliverySignatureErasureEnabled bool    `json:"unused_delivery_signature_erasure_enabled,omitempty"`
	BoundDeliverySignatureErasureEnabled  bool    `json:"bound_delivery_signature_erasure_enabled,omitempty"`
	BoundSignatureRecoveryEnabled         bool    `json:"bound_signature_restore_recovery_enabled,omitempty"`
	UnusedDeliveryPhotoTombstoneEnabled   bool    `json:"unused_delivery_photo_tombstone_enabled,omitempty"`
	BoundDeliveryPhotoErasureEnabled      bool    `json:"bound_delivery_photo_erasure_enabled,omitempty"`
	BoundPhotoRecoveryEnabled             bool    `json:"bound_photo_restore_recovery_enabled,omitempty"`
}

type Finding struct {
	FieldID  string `json:"field_id"`
	Decision string `json:"decision"`
	Reason   string `json:"reason"`
}

type Preview struct {
	Workspace
	CheckedAt   time.Time `json:"checked_at"`
	SourceFacts string    `json:"source_facts"`
	Findings    []Finding `json:"findings"`
}

func (s *Service) beginRead(ctx context.Context, scope Scope, jurisdiction string, guard Guard) (pgx.Tx, error) {
	if !scope.valid(jurisdiction) {
		return nil, ErrInvalid
	}
	if guard == nil {
		return nil, ErrForbidden
	}
	// A snapshot taken before an advisory-lock wait would see superseded
	// authority. READ COMMITTED plus the shared registry and policy locks
	// keeps these reads current and coherent through response construction.
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	if err = registryLock(ctx, tx, scope.TenantID, false); err == nil {
		err = guard(ctx, tx)
	}
	if err != nil {
		_ = tx.Rollback(ctx)
		return nil, err
	}
	return tx, nil
}

func loadWorkspace(ctx context.Context, tx pgx.Tx, scope Scope, jurisdiction string) (Workspace, error) {
	w := Workspace{Jurisdiction: jurisdiction, CatalogVersion: CatalogVersion, CatalogFingerprint: CatalogFingerprint(), Fields: scopeFields(jurisdiction)}
	v, err := current(ctx, tx, scope.TenantID, jurisdiction, "POLICY", PolicyID)
	if err != nil {
		return w, err
	}
	w.Revision, w.PolicyActive = v.Revision, v.Active
	if !v.Active {
		return w, nil
	}
	var p Policy
	if !strictDecode(v.Terms, &p) || !canonicalUUID(p.EvidenceID) || v.EvidenceID != p.EvidenceID {
		return w, fmt.Errorf("invalid stored erasure policy")
	}
	w.Policy = &p
	err = requireEvidence(ctx, tx, scope.TenantID, jurisdiction, v.EvidenceID)
	if errors.Is(err, ErrEvidence) {
		err = nil
	} else if err == nil {
		w.EvidenceCurrent = true
	}
	return w, err
}

func (s *Service) Workspace(ctx context.Context, scope Scope, jurisdiction string, guard Guard) (Workspace, error) {
	tx, err := s.beginRead(ctx, scope, jurisdiction, guard)
	if err != nil {
		return Workspace{}, err
	}
	defer tx.Rollback(ctx)
	w, err := loadWorkspace(ctx, tx, scope, jurisdiction)
	if err != nil {
		return w, err
	}
	w.NotificationPreferenceErasureEnabled = s.notificationPreferencesEnabled && jurisdiction == Global
	w.SavedAddressErasureEnabled = s.savedAddressesEnabled && jurisdiction != Global
	w.PrivateMediaErasureEnabled = s.privateMediaEnabled && jurisdiction != Global
	w.ReadyIdentityDocumentErasureEnabled = w.PrivateMediaErasureEnabled && s.readyIdentityDocumentsEnabled
	w.UnusedDeliverySignatureErasureEnabled = w.PrivateMediaErasureEnabled && s.unusedDeliverySignaturesEnabled
	w.BoundDeliveryPhotoErasureEnabled = w.PrivateMediaErasureEnabled && jurisdiction == "IN" && s.boundDeliveryPhotosEnabled
	w.UnusedDeliveryPhotoTombstoneEnabled = w.PrivateMediaErasureEnabled && jurisdiction == "IN" && s.unusedDeliveryPhotoEnabled
	w.BoundDeliverySignatureErasureEnabled = w.PrivateMediaErasureEnabled && s.boundDeliverySignaturesEnabled
	w.BoundSignatureRecoveryEnabled = w.PrivateMediaErasureEnabled && s.boundSignatureRecoveryEnabled
	w.BoundPhotoRecoveryEnabled = w.PrivateMediaErasureEnabled && jurisdiction == "IN" && s.boundPhotoRecoveryEnabled
	return w, tx.Commit(ctx)
}

const savedAddressHistoryRetained = "ERASED_RETAINING_HISTORY"

func (s *Service) SavedAddressErasureStatus(ctx context.Context, scope Scope, id string, guard Guard) (string, error) {
	if !s.savedAddressesEnabled {
		return "", ErrReceiptNotFound
	}
	status, err := s.countryErasureStatus(ctx, scope, id, guard, `SELECT commerce.saved_address_erasure_status($1,$2,$3)`)
	if err != nil {
		return "", err
	}
	switch status {
	case "ERASED", savedAddressHistoryRetained:
		return status, nil
	case "":
		return "", ErrReceiptNotFound
	default:
		return "", errors.New("commerce owner returned an unknown saved address erasure status")
	}
}

func (s *Service) PrivateMediaErasureStatus(ctx context.Context, scope Scope, id string, guard Guard) (string, error) {
	if !s.privateMediaEnabled {
		return "", ErrJobNotFound
	}
	return s.mediaErasureStatus(ctx, scope, id, guard, `SELECT media.private_media_erasure_status($1,$2,$3)`)
}

func (s *Service) UnusedDeliverySignatureErasureStatus(ctx context.Context, scope Scope, id string, guard Guard) (string, error) {
	if !s.privateMediaEnabled || !s.unusedDeliverySignaturesEnabled {
		return "", ErrJobNotFound
	}
	return s.mediaErasureStatus(ctx, scope, id, guard, `SELECT media.unused_delivery_signature_erasure_status($1,$2,$3)`)
}

// Accepted receipts remain readable when new reservations are paused.
func (s *Service) UnusedDeliveryPhotoTombstoneStatus(ctx context.Context, scope Scope, id string, guard Guard) (string, error) {
	if scope.IssuingCountry != "IN" {
		return "", ErrJobNotFound
	}
	status, err := s.countryErasureStatus(ctx, scope, id, guard, `SELECT media.unused_delivery_photo_tombstone_status($1,$2,$3)`)
	if err != nil {
		return "", err
	}
	switch status {
	case "PROVIDER_PROOF_REQUIRED":
		return status, nil
	case "":
		return "", ErrJobNotFound
	default:
		return "", errors.New("media owner returned an unknown delivery photo tombstone status")
	}
}

// Existing physical receipts remain readable while either execution flag is paused.
func (s *Service) BoundDeliveryPhotoErasureStatus(ctx context.Context, scope Scope, id string, guard Guard) (string, error) {
	if scope.IssuingCountry != "IN" {
		return "", ErrJobNotFound
	}
	return s.mediaErasureStatus(ctx, scope, id, guard, `SELECT media.bound_delivery_photo_erasure_status($1,$2,$3)`)
}

func (s *Service) BoundDeliverySignatureErasureStatus(ctx context.Context, scope Scope, id string, guard Guard) (string, error) {
	if !s.privateMediaEnabled || !s.boundDeliverySignaturesEnabled {
		return "", ErrJobNotFound
	}
	return s.mediaErasureStatus(ctx, scope, id, guard, `SELECT media.bound_delivery_signature_erasure_status($1,$2,$3)`)
}

func (s *Service) BoundDeliverySignatureRestoreRecoveryStatus(ctx context.Context, scope Scope, id string, guard Guard) (string, error) {
	if !s.privateMediaEnabled || !s.boundSignatureRecoveryEnabled {
		return "", ErrJobNotFound
	}
	status, err := s.countryErasureStatus(ctx, scope, id, guard, `SELECT media.bound_delivery_signature_restore_recovery_status($1,$2,$3)`)
	if err != nil {
		return "", err
	}
	switch status {
	case "PREPARED":
		return status, nil
	case "":
		return "", ErrJobNotFound
	default:
		return "", errors.New("media owner returned an unknown signature restore recovery status")
	}
}

// Prepared recovery history remains readable with current managed read
// permission while execution is paused.
func (s *Service) BoundDeliveryPhotoRestoreRecoveryStatus(ctx context.Context, scope Scope, id string, guard Guard) (string, error) {
	if scope.IssuingCountry != "IN" {
		return "", ErrJobNotFound
	}
	status, err := s.countryErasureStatus(ctx, scope, id, guard, `SELECT media.bound_delivery_photo_restore_recovery_status($1,$2,$3)`)
	if err != nil {
		return "", err
	}
	switch status {
	case "PREPARED", "RUNNING", "BLOCKED":
		return status, nil
	case "":
		return "", ErrJobNotFound
	default:
		return "", errors.New("media owner returned an unknown photo restore recovery status")
	}
}

func (s *Service) mediaErasureStatus(ctx context.Context, scope Scope, id string, guard Guard, statement string) (string, error) {
	status, err := s.countryErasureStatus(ctx, scope, id, guard, statement)
	if err != nil {
		return "", err
	}
	switch status {
	case "QUEUED", "RUNNING", "RETRY", "BLOCKED", "VERIFIED":
		return status, nil
	case "":
		return "", ErrJobNotFound
	default:
		return "", errors.New("media owner returned an unknown erasure status")
	}
}

func (s *Service) countryErasureStatus(ctx context.Context, scope Scope, id string, guard Guard, statement string) (string, error) {
	if !changeID.MatchString(id) {
		return "", ErrInvalid
	}
	tx, err := s.beginRead(ctx, scope, scope.IssuingCountry, guard)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	var status *string
	if err = tx.QueryRow(ctx, statement, scope.TenantID, scope.IssuingCountry, id).Scan(&status); err != nil {
		return "", err
	}
	if status == nil {
		return "", tx.Commit(ctx)
	}
	return *status, tx.Commit(ctx)
}

// Preview evaluates only registered policy and holds. It neither verifies an
// account exists nor observes current source-owner facts, and is never a receipt
// permitting a future worker to erase data.
func (s *Service) Preview(ctx context.Context, scope Scope, jurisdiction, subjectID string, guard Guard) (Preview, error) {
	if !opaqueID.MatchString(subjectID) {
		return Preview{}, ErrInvalid
	}
	tx, err := s.beginRead(ctx, scope, jurisdiction, guard)
	if err != nil {
		return Preview{}, err
	}
	defer tx.Rollback(ctx)
	w, err := loadWorkspace(ctx, tx, scope, jurisdiction)
	if err != nil {
		return Preview{}, err
	}
	rows, err := tx.Query(ctx, `SELECT DISTINCT v.field_id
		FROM configuration.erasure_registry_versions v
		JOIN configuration.erasure_registry_heads h USING (tenant_id,jurisdiction,kind,entity_id,revision)
		WHERE v.tenant_id=$1 AND v.subject_id=$2 AND v.kind='HOLD' AND v.active
		AND (v.jurisdiction=$3 OR (v.field_id='*' AND (v.jurisdiction='GLOBAL' OR $3='GLOBAL')))`, scope.TenantID, subjectID, jurisdiction)
	if err != nil {
		return Preview{}, err
	}
	holds := map[string]bool{}
	for rows.Next() {
		var field string
		if err = rows.Scan(&field); err != nil {
			rows.Close()
			return Preview{}, err
		}
		holds[field] = true
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return Preview{}, err
	}
	result := Preview{Workspace: w, SourceFacts: "NOT_CHECKED", Findings: make([]Finding, 0, len(w.Fields))}
	if err = tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&result.CheckedAt); err != nil {
		return Preview{}, err
	}
	for _, field := range w.Fields {
		f := Finding{FieldID: field.ID, Decision: "REVIEW", Reason: "NO_ACTIVE_RULE"}
		switch {
		case holds["*"] || holds[field.ID]:
			f.Decision, f.Reason = "HELD", "CURRENT_HOLD"
		case w.Policy != nil && w.Policy.CatalogFingerprint != w.CatalogFingerprint:
			f.Reason = "CATALOG_CHANGED"
		case w.Policy != nil && !w.EvidenceCurrent:
			f.Reason = "EVIDENCE_REFERENCE_UNAVAILABLE"
		case w.Policy != nil:
			for _, rule := range w.Policy.Rules {
				if rule.FieldID == field.ID && rule.Trigger == "EFFECTIVE_ACCOUNT_DELETION" {
					f.Reason = "SOURCE_AND_APPROVAL_REVIEW_REQUIRED"
					if rule.Decision == "RETAIN" {
						f.Decision, f.Reason = "RETAIN", "REGISTERED_RETAIN_RULE"
					} else if rule.Decision == "ERASE" {
						f.Reason = "ERASURE_APPROVAL_REQUIRED"
					}
					break
				}
			}
		}
		result.Findings = append(result.Findings, f)
	}
	return result, tx.Commit(ctx)
}
