//go:build linux || darwin

package mediaerasurejournal

import "context"

// PhotoPendingRecoveryRequest binds a fresh independently approved recovery
// to one unresolved photo bundle in the original pinned restore incident.
type PhotoPendingRecoveryRequest PendingRecoveryRequest

func (r PhotoPendingRecoveryRequest) Valid() bool {
	return r.Pin.Scope.Country == "IN" && PendingRecoveryRequest(r).validForCohort(CohortUnusedDeliveryPhoto)
}

// PhotoPendingRecoveryGuard holds the exact fresh owner reservation, current
// retention and lease, and the original photo quarantine while apply runs.
// Independent journal and pin writers must be quiesced for this operation.
type PhotoPendingRecoveryGuard interface {
	WithPhotoPendingRecoveryAuthorization(context.Context, PhotoPendingRecoveryRequest, string, func(context.Context) error) error
	CheckPhotoRecoveryPin(context.Context, RestorePin) error
}

// RecoverPhotoPendingReceipt reserves a signed successor containing only the
// new approval index and PENDING receipt. It grants no provider write access
// and cannot change the independently mounted pin or owner quarantine.
func (a *ProtectionAuthority) RecoverPhotoPendingReceipt(ctx context.Context, request PhotoPendingRecoveryRequest, guard PhotoPendingRecoveryGuard) (CheckpointRef, error) {
	if ctx == nil || a == nil || a.journal == nil || a.journal.cohort != CohortUnusedDeliveryPhoto ||
		guard == nil || !request.Valid() || !a.journal.acceptsAnchor(request.Candidate.Anchor) {
		return CheckpointRef{}, ErrInvalid
	}
	return a.recoverPendingReceipt(ctx, PendingRecoveryRequest(request), photoPendingRecoveryGuard{guard})
}

// ReadProtectedPhotoPendingRecovery authenticates the original and fresh
// photo receipts against the exact reserved latest head without publishing.
// Physical execution additionally requires held owner and provider fences.
func (s *CheckpointStore) ReadProtectedPhotoPendingRecovery(ctx context.Context, journal *Directory, maxFiles int,
	request PhotoPendingRecoveryRequest, expected CheckpointRef, checkPin func(context.Context, RestorePin) error) (PendingReceipt, PendingReceipt, error) {
	if !request.Valid() {
		return PendingReceipt{}, PendingReceipt{}, ErrInvalid
	}
	return s.readProtectedPendingRecovery(ctx, journal, maxFiles, PendingRecoveryRequest(request), expected, checkPin)
}

// RecoverPhotoReservedVerifiedReceipt records read-only proof that the exact
// fresh two-object recovery is complete. Its successor stays fenced until a
// separate incident is independently adopted and owner reconciliation succeeds.
func (a *ProtectionAuthority) RecoverPhotoReservedVerifiedReceipt(ctx context.Context, request PhotoPendingRecoveryRequest, expectedPending CheckpointRef,
	successorRestoreID string, guard PhotoPendingRecoveryGuard, observer PhotoRecoveryProviderObserver) (CheckpointRef, error) {
	if ctx == nil || a == nil || a.journal == nil || a.journal.cohort != CohortUnusedDeliveryPhoto ||
		guard == nil || observer == nil || !request.Valid() {
		return CheckpointRef{}, ErrInvalid
	}
	return a.recoverReservedVerifiedReceipt(ctx, PendingRecoveryRequest(request), expectedPending, successorRestoreID,
		photoPendingRecoveryGuard{guard}, photoRecoveryObserver{observer})
}

// PhotoRecoveryCompletionGuard holds owner proof for the exact reconciled
// photo asset under the independently adopted successor. Other assets can
// still keep the namespace quarantined.
type PhotoRecoveryCompletionGuard interface {
	CheckPhotoRecoveryPin(context.Context, RestorePin) error
	WithPhotoReconciledRecoverySuccessor(context.Context, RestorePin, string, string, func(context.Context) error) error
}

// AdoptPhotoVerifiedRecoveryCompletion clears only the exact protected
// completion fence. It neither moves the pin nor releases owner serving.
func (a *ProtectionAuthority) AdoptPhotoVerifiedRecoveryCompletion(ctx context.Context, pin RestorePin, guard PhotoRecoveryCompletionGuard) error {
	if ctx == nil || a == nil || a.journal == nil || a.journal.cohort != CohortUnusedDeliveryPhoto ||
		guard == nil || !pin.Valid() || pin.Scope.Country != "IN" {
		return ErrInvalid
	}
	return a.adoptVerifiedRecoveryCompletion(ctx, pin, photoCompletionGuard{guard})
}

type photoPendingRecoveryGuard struct{ PhotoPendingRecoveryGuard }

func (g photoPendingRecoveryGuard) CheckRecoveryPin(ctx context.Context, pin RestorePin) error {
	return g.CheckPhotoRecoveryPin(ctx, pin)
}
func (g photoPendingRecoveryGuard) WithPendingRecoveryAuthorization(ctx context.Context, request PendingRecoveryRequest, inventory string, apply func(context.Context) error) error {
	return g.WithPhotoPendingRecoveryAuthorization(ctx, PhotoPendingRecoveryRequest(request), inventory, apply)
}

type photoCompletionGuard struct{ PhotoRecoveryCompletionGuard }

func (g photoCompletionGuard) CheckRecoveryPin(ctx context.Context, pin RestorePin) error {
	return g.CheckPhotoRecoveryPin(ctx, pin)
}
func (g photoCompletionGuard) WithReconciledRecoverySuccessor(ctx context.Context, pin RestorePin, inventory, verified string, apply func(context.Context) error) error {
	return g.WithPhotoReconciledRecoverySuccessor(ctx, pin, inventory, verified, apply)
}
