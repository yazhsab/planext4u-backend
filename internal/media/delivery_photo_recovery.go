//go:build linux || darwin

package media

import (
	"context"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

// PhotoBundleRecoveryRequest selects one prior receipt and its independently
// protected fresh approval in the same original restore incident.
type PhotoBundleRecoveryRequest struct {
	RestoreID             string
	OriginalPendingSHA256 string
	PendingSHA256         string
}

func (r PhotoBundleRecoveryRequest) valid() bool {
	return canonicalSignatureUUID(r.RestoreID) && validSignaturePurgeDigest(r.OriginalPendingSHA256) &&
		validSignaturePurgeDigest(r.PendingSHA256) && r.OriginalPendingSHA256 != r.PendingSHA256
}

// PhotoBundleRecoveryAuthorization combines current owner authority with
// independently held writer fences for both provider namespaces.
type PhotoBundleRecoveryAuthorization struct {
	Pin              mediaerasurejournal.RestorePin
	OriginalPending  mediaerasurejournal.PendingReceipt
	Pending          mediaerasurejournal.PendingReceipt
	Asset            Asset
	OriginalMetadata ObjectMetadata
	Cutoff           time.Time
	CheckExclusive   func(context.Context) error
	Historical       *PhotoHistoricalRecoveryInventory
}

// PhotoHistoricalRecoveryInventory is provided only after a separate reviewer
// signs the exact inventory. CheckExclusive must continue to verify that
// approval together with current owner authority and the writer fence.
type PhotoHistoricalRecoveryInventory struct {
	Inventory PhotoRecoveryInventory
	SHA256    string
}

// PhotoBundleRecoveryAuthority must authenticate the exact receipt pair,
// retain live owner approval/retention locks, prove admitted requests drained,
// and hold both namespace writer fences throughout apply. The database lease
// alone does not implement this provider authority.
type PhotoBundleRecoveryAuthority interface {
	WithExclusivePhotoRecovery(context.Context, PhotoBundleRecoveryRequest, func(context.Context, PhotoBundleRecoveryAuthorization) error) error
}
