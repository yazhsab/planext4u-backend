package media

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

const maxPhotoRestoreAssets = 5461

type photoRestoreItem struct {
	AssetID                string    `json:"asset_id"`
	OwnerID                string    `json:"owner_id"`
	TaskID                 string    `json:"task_id"`
	OrderID                string    `json:"order_id"`
	CustomerID             string    `json:"customer_id"`
	UsedPhotoID            string    `json:"used_photo_id"`
	DerivedVersionID       string    `json:"derived_version_id"`
	DerivedSHA256          string    `json:"derived_sha256"`
	ProcessingVersion      string    `json:"processing_version"`
	OriginalChangeID       string    `json:"original_change_id"`
	RetainedRevision       int64     `json:"retained_revision"`
	TombstoneRevision      int64     `json:"tombstone_revision"`
	ProviderVersionID      string    `json:"provider_version_id"`
	ProviderChecksumSHA256 string    `json:"provider_checksum_sha256"`
	UploadExpiresAt        time.Time `json:"upload_expires_at"`
	LastRetainedAt         time.Time `json:"last_retained_at"`
	AnchorSHA256           string    `json:"anchor_sha256"`
	ApprovalChangeID       string    `json:"approval_change_id"`
	PolicyRevision         int64     `json:"policy_revision"`
	EvidenceID             string    `json:"evidence_id"`
	CatalogSHA256          string    `json:"catalog_sha256"`
	AuthorizedAt           time.Time `json:"authorized_at"`
	CutoffAt               time.Time `json:"cutoff_at"`
	PendingSHA256          string    `json:"pending_sha256"`
	VerifiedSHA256         *string   `json:"verified_sha256"`
}

type photoRestoreEntry struct {
	item   photoRestoreItem
	status mediaerasurejournal.Status
}

// BoundPhotoRestorePlan can only be constructed by authenticating the exact
// independent checkpoint and complete photo journal. Its private manifest is
// never returned to application clients.
type BoundPhotoRestorePlan struct {
	pin       mediaerasurejournal.RestorePin
	receipts  string
	inventory string
	manifest  []byte
	entries   []photoRestoreEntry
	pending   int
}

func LoadBoundPhotoRestorePlan(ctx context.Context, pin mediaerasurejournal.RestorePin, journal *mediaerasurejournal.Directory, store *mediaerasurejournal.CheckpointStore, verifier ed25519.PublicKey, maxFiles int) (BoundPhotoRestorePlan, error) {
	return loadBoundPhotoRestorePlan(ctx, pin, journal, store, verifier, maxFiles, false)
}

// LoadBoundPhotoRecoveryReconciliationPlan admits only the independently pinned
// completion successor for staged owner reconciliation. Ordinary Media startup
// must keep using LoadBoundPhotoRestorePlan and PinnedLatest.
func LoadBoundPhotoRecoveryReconciliationPlan(ctx context.Context, pin mediaerasurejournal.RestorePin, journal *mediaerasurejournal.Directory, store *mediaerasurejournal.CheckpointStore, verifier ed25519.PublicKey, maxFiles int) (BoundPhotoRestorePlan, error) {
	return loadBoundPhotoRestorePlan(ctx, pin, journal, store, verifier, maxFiles, true)
}

func loadBoundPhotoRestorePlan(ctx context.Context, pin mediaerasurejournal.RestorePin, journal *mediaerasurejournal.Directory, store *mediaerasurejournal.CheckpointStore, verifier ed25519.PublicKey, maxFiles int, staged bool) (BoundPhotoRestorePlan, error) {
	if ctx == nil || !pin.Valid() || pin.Scope.Country != "IN" || journal == nil || store == nil || journal.JournalID() != pin.JournalID || len(verifier) != ed25519.PublicKeySize {
		return BoundPhotoRestorePlan{}, ErrInvalidRequest
	}
	load := store.PinnedLatest
	if staged {
		load = store.PinnedRestoreLatest
	}
	head, err := load(ctx, pin)
	if err != nil {
		return BoundPhotoRestorePlan{}, ErrDependency
	}
	inventory, err := journal.Reconcile(ctx, maxFiles, head, pin.Checkpoint, verifier)
	if err != nil || inventory.Cohort != mediaerasurejournal.CohortUnusedDeliveryPhoto || inventory.JournalID != pin.JournalID || !boundSignatureDigest(inventory.SHA256) {
		return BoundPhotoRestorePlan{}, ErrDependency
	}
	receipts, err := head.Checkpoint.TerminalPhotoReceiptsSHA256(pin.Scope)
	if err != nil {
		return BoundPhotoRestorePlan{}, ErrDependency
	}
	plan := BoundPhotoRestorePlan{pin: pin, inventory: inventory.SHA256, receipts: receipts}
	items := make([]photoRestoreItem, 0)
	for _, history := range inventory.Assets {
		anchor := history.Anchor
		if anchor.Scope.NamespaceID != pin.Scope.NamespaceID {
			continue
		}
		if anchor.Scope.TenantID != pin.Scope.TenantID || anchor.Scope.Country != "IN" || anchor.NamespaceSHA256 != pin.Scope.NamespaceSHA256 || anchor.Cohort != mediaerasurejournal.CohortUnusedDeliveryPhoto || len(history.Approvals) == 0 || len(items) == maxPhotoRestoreAssets {
			return BoundPhotoRestorePlan{}, ErrDependency
		}
		status := history.Approvals[len(history.Approvals)-1]
		pending := status.Pending.Pending
		anchorSHA, err := mediaerasurejournal.AnchorDigest(anchor)
		if err != nil || pending.Anchor != anchor || !status.Pending.Valid() {
			return BoundPhotoRestorePlan{}, ErrDependency
		}
		item := photoRestoreItem{AssetID: anchor.Scope.AssetID, OwnerID: anchor.Scope.SubjectID, TaskID: anchor.ResourceID,
			OrderID: anchor.PhotoBundle.OrderID, CustomerID: anchor.PhotoBundle.CustomerID, UsedPhotoID: anchor.PhotoBundle.UsedPhotoID,
			DerivedVersionID: anchor.PhotoBundle.DerivedVersionID, DerivedSHA256: anchor.PhotoBundle.DerivedSHA256, ProcessingVersion: anchor.PhotoBundle.ProcessingVersion,
			OriginalChangeID: anchor.OriginalChangeID, RetainedRevision: anchor.RetainedRevision, TombstoneRevision: anchor.TombstoneRevision,
			ProviderVersionID: anchor.ProviderVersionID, ProviderChecksumSHA256: anchor.ProviderSHA256, UploadExpiresAt: anchor.UploadExpiresAt, LastRetainedAt: anchor.LastRetainedAt,
			AnchorSHA256: anchorSHA, ApprovalChangeID: pending.ApprovalChangeID, PolicyRevision: pending.PolicyRevision, EvidenceID: pending.EvidenceID, CatalogSHA256: pending.CatalogSHA256,
			AuthorizedAt: pending.AuthorizedAt, CutoffAt: pending.CutoffAt, PendingSHA256: status.Pending.SHA256}
		if status.Verified == nil {
			plan.pending++
		} else {
			if !status.Verified.Valid() || status.Verified.Verified.Lookup != pending.Lookup() || status.Verified.Verified.PendingSHA256 != status.Pending.SHA256 || status.Verified.Verified.ObservedAt.Before(pending.AuthorizedAt) {
				return BoundPhotoRestorePlan{}, ErrDependency
			}
			item.VerifiedSHA256 = &status.Verified.SHA256
		}
		items = append(items, item)
		plan.entries = append(plan.entries, photoRestoreEntry{item, status})
	}
	manifest, err := json.Marshal(items)
	if err != nil || len(manifest) > 16<<20 {
		return BoundPhotoRestorePlan{}, ErrDependency
	}
	plan.manifest = manifest
	return plan, nil
}

func (plan BoundPhotoRestorePlan) Checkpoint() PhotoRestoreCheckpoint {
	if !plan.pin.Valid() {
		return PhotoRestoreCheckpoint{}
	}
	pin := plan.pin
	return PhotoRestoreCheckpoint{PhotoRestoreScope: PhotoRestoreScope{TenantID: uuid.MustParse(pin.Scope.TenantID), Country: pin.Scope.Country, NamespaceID: uuid.MustParse(pin.Scope.NamespaceID)},
		JournalID: uuid.MustParse(pin.JournalID), RestoreID: uuid.MustParse(pin.RestoreID), DescriptorSHA256: pin.Scope.NamespaceSHA256, JournalDescriptorSHA256: pin.JournalSHA256, Ref: pin.Checkpoint, InventorySHA256: plan.inventory, TerminalReceiptsSHA256: plan.receipts}
}

type BoundPhotoRestoreVerifier interface {
	VerifyPhotoBundleRestore(context.Context, mediaerasurejournal.Status) (string, time.Time, error)
}
type BoundPhotoRestoreResult struct {
	Status             string `json:"status"`
	Generation         uint64 `json:"checkpoint_generation"`
	Assets             int    `json:"assets"`
	Pending            int    `json:"pending"`
	ProviderReconciled int    `json:"provider_reconciled"`
	LocalTombstones    int    `json:"local_tombstones"`
}

// Summary exposes only aggregate operator progress. Private asset, delivery and
// provider locators stay inside the authenticated plan.
func (plan BoundPhotoRestorePlan) Summary() BoundPhotoRestoreResult {
	return BoundPhotoRestoreResult{Status: "BLOCKED", Generation: plan.pin.Checkpoint.Generation, Assets: len(plan.entries), Pending: plan.pending}
}

type BoundPhotoRestorer struct {
	pool *pgxpool.Pool
	plan BoundPhotoRestorePlan
}

func NewBoundPhotoRestorer(pool *pgxpool.Pool, plan BoundPhotoRestorePlan) (*BoundPhotoRestorer, error) {
	if pool == nil || !plan.pin.Valid() || plan.pin.Scope.Country != "IN" || !boundSignatureDigest(plan.inventory) || len(plan.manifest) == 0 || len(plan.manifest) > 16<<20 {
		return nil, ErrInvalidRequest
	}
	return &BoundPhotoRestorer{pool, plan}, nil
}

func (r *BoundPhotoRestorer) query(ctx context.Context, target any, sql string, args ...any) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return ErrDependency
	}
	defer func() {
		rollback, stop := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer stop()
		_ = tx.Rollback(rollback)
	}()
	var owner bool
	if err := tx.QueryRow(ctx, `SELECT current_user='planext4u_media_owner'`).Scan(&owner); err != nil || !owner {
		return ErrDependency
	}
	if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout='3s'; SET LOCAL statement_timeout='15s'`); err != nil {
		return ErrDependency
	}
	pin := r.plan.pin
	// Use the same scope lock as the restore functions and keep it until
	// their mutation commits. A second statement sees the current receipts.
	if err := checkPhotoRestoreScope(tx.QueryRow(ctx, `SELECT
		pg_try_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature-schema',0))
		AND pg_try_advisory_xact_lock_shared(hashtextextended('media-delivery-photo-storage-schema',0))
		AND pg_try_advisory_xact_lock(hashtextextended('media-delivery-photo-scope:'||$1::uuid::text||':'||$2::text,0))`,
		pin.Scope.TenantID, pin.Scope.Country)); err != nil {
		return err
	}
	if err := photoTerminalReceiptsReady(ctx, tx, pin.Scope, r.plan.receipts); err != nil {
		return err
	}
	if err := tx.QueryRow(ctx, sql, args...).Scan(target); err != nil || tx.Commit(ctx) != nil {
		return ErrDependency
	}
	return nil
}

func (r *BoundPhotoRestorer) Begin(ctx context.Context) (string, error) {
	if ctx == nil {
		return "", ErrInvalidRequest
	}
	pin := r.plan.pin
	var status string
	err := r.query(ctx, &status, `SELECT media.begin_bound_delivery_photo_restore($1,$2,$3,$4,$5,$6,$7,$8,$9,$10::jsonb,$11)`, pin.Scope.TenantID, pin.Scope.Country, pin.Scope.NamespaceID, pin.Scope.NamespaceSHA256, pin.JournalID, pin.JournalSHA256, int64(pin.Checkpoint.Generation), pin.Checkpoint.SHA256, r.plan.inventory, r.plan.manifest, pin.RestoreID)
	return status, err
}
func (r *BoundPhotoRestorer) Reapply(ctx context.Context, asset string, proof string, at time.Time) (string, error) {
	if ctx == nil || !canonicalSignatureUUID(asset) || (proof == "") != at.IsZero() || proof != "" && !boundSignatureDigest(proof) {
		return "", ErrInvalidRequest
	}
	var digest, observed any
	if proof != "" {
		digest, observed = proof, at.UTC()
	}
	pin := r.plan.pin
	var status string
	err := r.query(ctx, &status, `SELECT media.reapply_bound_delivery_photo_restore_asset($1,$2,$3,$4,$5,$6,$7,$8)`, pin.Scope.TenantID, pin.Scope.Country, pin.Scope.NamespaceID, pin.Checkpoint.SHA256, pin.RestoreID, asset, digest, observed)
	return status, err
}
func (r *BoundPhotoRestorer) Finish(ctx context.Context) (string, error) {
	if ctx == nil {
		return "", ErrInvalidRequest
	}
	pin := r.plan.pin
	var status string
	err := r.query(ctx, &status, `SELECT media.finish_bound_delivery_photo_restore($1,$2,$3,$4,$5)`, pin.Scope.TenantID, pin.Scope.Country, pin.Scope.NamespaceID, pin.Checkpoint.SHA256, pin.RestoreID)
	return status, err
}

// Reconcile durably quarantines first, then replays only logical tombstones.
// Provider access is read-only and absence must cover both exact objects. A
// pending or unobservable bundle keeps quarantine closed; it never grants new
// physical deletion authority. checkPin must reread the independent incident.
func (r *BoundPhotoRestorer) Reconcile(ctx context.Context, verifier BoundPhotoRestoreVerifier, checkPin func(context.Context) error) (BoundPhotoRestoreResult, error) {
	plan := r.plan
	result := BoundPhotoRestoreResult{Status: "BLOCKED", Generation: plan.pin.Checkpoint.Generation, Assets: len(plan.entries), Pending: plan.pending}
	if ctx == nil || checkPin == nil {
		return result, ErrInvalidRequest
	}
	if err := checkPin(ctx); err != nil {
		return result, err
	}
	status, err := r.Begin(ctx)
	if err != nil || (status != "QUARANTINED" && status != "RELEASED") {
		return result, ErrDependency
	}
	result.Status = "QUARANTINED"
	for _, entry := range plan.entries {
		if err := checkPin(ctx); err != nil {
			return result, err
		}
		var proof string
		var observed time.Time
		if entry.status.Verified != nil && verifier != nil {
			if sum, at, err := verifier.VerifyPhotoBundleRestore(ctx, entry.status); err == nil && boundSignatureDigest(sum) && !at.IsZero() {
				proof, observed = sum, at.UTC()
			}
		}
		if status == "RELEASED" && proof == "" {
			return result, ErrDependency
		}
		if err := checkPin(ctx); err != nil {
			return result, err
		}
		state, err := r.Reapply(ctx, entry.item.AssetID, proof, observed)
		if err != nil {
			return result, err
		}
		switch {
		case state == "RECONCILED" && proof != "":
			result.ProviderReconciled++
		case state == "TOMBSTONED" && proof == "":
			result.LocalTombstones++
		case state == "QUARANTINED" || state == "RECONCILED" && proof == "":
		default:
			return result, ErrDependency
		}
	}
	if err := checkPin(ctx); err != nil {
		return result, err
	}
	if result.Pending != 0 || result.ProviderReconciled != result.Assets {
		return result, nil
	}
	status, err = r.Finish(ctx)
	if err != nil {
		return result, err
	}
	if status == "QUARANTINED" {
		return result, nil
	}
	if status != "RELEASED" {
		return result, ErrDependency
	}
	checkpoint := plan.Checkpoint()
	if err := photoRestoreCheckpointReady(ctx, r.pool, checkpoint); err != nil {
		return result, err
	}
	if err := checkPin(ctx); err != nil {
		return result, err
	}
	result.Status = "RELEASED"
	return result, nil
}

var _ BoundPhotoRestoreVerifier = (*S3DeliveryPhotoRestoreVerifier)(nil)
