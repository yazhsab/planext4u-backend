//go:build linux || darwin

package mediaerasurejournal

import "context"

// PhotoVerifiedRecoveryRequest selects an existing two-object photo receipt.
// It supplies no new approval or authority to delete provider versions.
type PhotoVerifiedRecoveryRequest VerifiedRecoveryRequest

// PhotoRecoveryQuarantineGuard holds the exact unreleased photo restore
// incident during observation and checkpoint publication. It must re-read the
// independent incident pin without taking the checkpoint store lock.
type PhotoRecoveryQuarantineGuard interface {
	WithPhotoRecoveryQuarantine(context.Context, RestorePin, string, func(context.Context) error) error
	CheckPhotoRecoveryPin(context.Context, RestorePin) error
}

// PhotoRecoveryProviderObserver verifies both original and processed objects
// through a separate read-only provider identity.
type PhotoRecoveryProviderObserver interface {
	VerifyPendingPhotoBundleRestore(context.Context, PendingReceipt) (Verified, error)
}

// RecoverPhotoVerifiedReceipt protects the one VERIFIED receipt for an already
// completed photo purge. The existing predecessor and every unrelated journal
// commitment remain unchanged. The independent pin and owner quarantine are
// never advanced or released by this operation.
func (a *ProtectionAuthority) RecoverPhotoVerifiedReceipt(ctx context.Context, request PhotoVerifiedRecoveryRequest,
	guard PhotoRecoveryQuarantineGuard, observer PhotoRecoveryProviderObserver) (CheckpointRef, error) {
	prior := VerifiedRecoveryRequest(request)
	if ctx == nil || a == nil || a.journal == nil || a.journal.cohort != CohortUnusedDeliveryPhoto ||
		guard == nil || observer == nil || !prior.valid() || request.Pin.Scope.Country != "IN" {
		return CheckpointRef{}, ErrInvalid
	}
	return a.recoverVerifiedReceipt(ctx, prior, photoRecoveryGuard{guard}, photoRecoveryObserver{observer})
}

type photoRecoveryGuard struct{ PhotoRecoveryQuarantineGuard }

func (g photoRecoveryGuard) CheckRecoveryPin(ctx context.Context, pin RestorePin) error {
	return g.CheckPhotoRecoveryPin(ctx, pin)
}

func (g photoRecoveryGuard) WithRecoveryQuarantine(ctx context.Context, pin RestorePin, inventory string, apply func(context.Context) error) error {
	return g.WithPhotoRecoveryQuarantine(ctx, pin, inventory, apply)
}

type photoRecoveryObserver struct{ PhotoRecoveryProviderObserver }

func (o photoRecoveryObserver) VerifyPendingSignatureOriginalRestore(ctx context.Context, pending PendingReceipt) (Verified, error) {
	if !pending.Valid() || pending.Pending.Anchor.Cohort != CohortUnusedDeliveryPhoto {
		return Verified{}, ErrInvalid
	}
	return o.VerifyPendingPhotoBundleRestore(ctx, pending)
}
