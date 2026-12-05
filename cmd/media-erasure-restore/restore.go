//go:build linux || darwin

package main

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

const (
	previewed   = "PREVIEW"
	quarantined = "QUARANTINED"
	tombstoned  = "TOMBSTONED"
	reconciled  = "RECONCILED"
	released    = "RELEASED"
	blocked     = "BLOCKED"

	maxManifestAssets = 5461
	maxManifestBytes  = 16 << 20
)

var errRestoreBlocked = errors.New("media restore authority blocked")

type restorePin = mediaerasurejournal.RestorePin

// manifestItem is the exact Media16 owner ABI. It contains private locators
// for the owner transaction and is never emitted as command output.
type manifestItem struct {
	AssetID                string    `json:"asset_id"`
	OwnerID                string    `json:"owner_id"`
	TaskID                 string    `json:"task_id"`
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

type restoreEntry struct {
	item   manifestItem
	status mediaerasurejournal.Status
}

type restorePlan struct {
	pin       restorePin
	inventory string
	manifest  []byte
	entries   []restoreEntry
	pending   int
}

type restoreResult struct {
	Status             string `json:"status"`
	Generation         uint64 `json:"checkpoint_generation"`
	Assets             int    `json:"assets"`
	Pending            int    `json:"pending"`
	Verified           int    `json:"verified"`
	ProviderReconciled int    `json:"provider_reconciled"`
	LocalTombstones    int    `json:"local_tombstones"`
	RecoverablePending int    `json:"recoverable_pending,omitempty"`
}

func (plan restorePlan) result(state string) restoreResult {
	return restoreResult{
		Status: state, Generation: plan.pin.Checkpoint.Generation,
		Assets: len(plan.entries), Pending: plan.pending, Verified: len(plan.entries) - plan.pending,
	}
}

// loadRestorePlan authenticates the whole mounted inventory before selecting
// the exact country and namespace. A conflicting same-namespace entry blocks
// the operation rather than disappearing from the projection.
func projectRestorePlan(pin restorePin, inventory mediaerasurejournal.Inventory) (restorePlan, error) {
	if !pin.Valid() || inventory.JournalID != pin.JournalID || !validSHA(inventory.SHA256) {
		return restorePlan{}, errRestoreBlocked
	}
	plan := restorePlan{pin: pin, inventory: inventory.SHA256}
	items := make([]manifestItem, 0)
	for _, history := range inventory.Assets {
		anchor := history.Anchor
		if anchor.Scope.NamespaceID != pin.Scope.NamespaceID {
			continue
		}
		if anchor.Scope.TenantID != pin.Scope.TenantID || anchor.Scope.Country != pin.Scope.Country ||
			anchor.NamespaceSHA256 != pin.Scope.NamespaceSHA256 || len(history.Approvals) == 0 ||
			len(items) == maxManifestAssets {
			return restorePlan{}, errRestoreBlocked
		}
		// Inventory guarantees ascending and unique revisions. Only the
		// latest approval can carry an asset's release decision.
		status := history.Approvals[len(history.Approvals)-1]
		pending := status.Pending.Pending
		anchorSHA, err := mediaerasurejournal.AnchorDigest(anchor)
		if err != nil || pending.Anchor != anchor || !validSHA(status.Pending.SHA256) {
			return restorePlan{}, errRestoreBlocked
		}
		item := manifestItem{
			AssetID: anchor.Scope.AssetID, OwnerID: anchor.Scope.SubjectID, TaskID: anchor.ResourceID,
			OriginalChangeID: anchor.OriginalChangeID, RetainedRevision: anchor.RetainedRevision, TombstoneRevision: anchor.TombstoneRevision,
			ProviderVersionID: anchor.ProviderVersionID, ProviderChecksumSHA256: anchor.ProviderSHA256,
			UploadExpiresAt: anchor.UploadExpiresAt, LastRetainedAt: anchor.LastRetainedAt, AnchorSHA256: anchorSHA,
			ApprovalChangeID: pending.ApprovalChangeID, PolicyRevision: pending.PolicyRevision, EvidenceID: pending.EvidenceID,
			CatalogSHA256: pending.CatalogSHA256, AuthorizedAt: pending.AuthorizedAt, CutoffAt: pending.CutoffAt,
			PendingSHA256: status.Pending.SHA256,
		}
		if status.Verified == nil {
			plan.pending++
		} else {
			item.VerifiedSHA256 = &status.Verified.SHA256
		}
		items = append(items, item)
		plan.entries = append(plan.entries, restoreEntry{item: item, status: status})
	}
	manifest, err := json.Marshal(items)
	if err != nil || len(manifest) > maxManifestBytes {
		return restorePlan{}, errRestoreBlocked
	}
	plan.manifest = manifest
	return plan, nil
}

type providerVerifier interface {
	VerifySignatureOriginalRestore(context.Context, mediaerasurejournal.Status) (string, time.Time, error)
}

type providerObservation struct {
	SHA256     string
	ObservedAt time.Time
}

type ownerRestorer interface {
	Begin(context.Context, restorePlan) (string, error)
	Reapply(context.Context, restorePlan, string, *providerObservation) (string, error)
	Finish(context.Context, restorePlan) (string, error)
	Ready(context.Context, restorePlan) (bool, error)
}

// applyRestore opens the durable quarantine before any provider observation.
// Owner methods use separate committed transactions and can be replayed with
// the same independently retained restore ID.
func applyRestore(ctx context.Context, plan restorePlan, owner ownerRestorer, provider providerVerifier, checkPin func(context.Context) error) (restoreResult, error) {
	result := plan.result(blocked)
	if err := checkPin(ctx); err != nil {
		return result, err
	}
	state, err := owner.Begin(ctx, plan)
	if err != nil || (state != quarantined && state != released) {
		return result, errRestoreBlocked
	}
	if state == quarantined {
		result.Status = quarantined
	}
	for _, entry := range plan.entries {
		var proof *providerObservation
		if entry.item.VerifiedSHA256 != nil && provider != nil {
			sum, observedAt, err := provider.VerifySignatureOriginalRestore(ctx, entry.status)
			if err == nil && validSHA(sum) && !observedAt.IsZero() {
				proof = &providerObservation{SHA256: sum, ObservedAt: observedAt.UTC()}
			}
		}
		if state == released && proof == nil {
			// A previous exact incident release is never a substitute
			// for an independent current provider observation.
			return result, errRestoreBlocked
		}
		status, err := owner.Reapply(ctx, plan, entry.item.AssetID, proof)
		if err != nil {
			return result, errRestoreBlocked
		}
		switch {
		case status == reconciled && proof != nil:
			result.ProviderReconciled++
		case status == tombstoned && proof == nil:
			result.LocalTombstones++
		case status == reconciled && proof == nil:
			// A retained older database observation cannot satisfy the
			// command's current provider verification requirement.
		case status == quarantined:
			// The scope is still fenced. The operator must investigate.
		default:
			return result, errRestoreBlocked
		}
	}
	if err := checkPin(ctx); err != nil {
		return result, err
	}
	if plan.pending != 0 || result.ProviderReconciled != len(plan.entries) {
		return result, nil
	}
	finished, err := owner.Finish(ctx, plan)
	if err == nil && finished == quarantined && state == quarantined {
		return result, nil
	}
	if err != nil || finished != released {
		return result, errRestoreBlocked
	}
	ready, err := owner.Ready(ctx, plan)
	if err != nil || !ready {
		return result, errRestoreBlocked
	}
	if err := checkPin(ctx); err != nil {
		return result, err
	}
	result.Status = released
	return result, nil
}
