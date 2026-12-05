//go:build linux || darwin

package mediaerasurejournal

import "context"

// TerminalPhotoErasureIntent freezes the privately reviewed inventory before
// a writer may touch either key. It remains a restore fence after deletion,
// until independently verified terminal reconciliation can adopt a successor.
type TerminalPhotoErasureIntent struct {
	Pin                   RestorePin `json:"pin"`
	Asset                 Scope      `json:"asset"`
	EvidenceSHA256        string     `json:"evidence_sha256"`
	PlanSHA256            string     `json:"plan_sha256"`
	InventorySHA256       string     `json:"inventory_sha256"`
	VersionManifestSHA256 string     `json:"version_manifest_sha256"`
	WriterTrustSHA256     string     `json:"writer_trust_sha256"`
	ReviewerTrustSHA256   string     `json:"reviewer_trust_sha256"`
}

func (i TerminalPhotoErasureIntent) Valid() bool {
	return i.Pin.Valid() && i.Asset.valid() && i.Asset.Country == "IN" &&
		i.Asset.TenantID == i.Pin.Scope.TenantID && i.Asset.Country == i.Pin.Scope.Country &&
		i.Asset.NamespaceID == i.Pin.Scope.NamespaceID && validDigest(i.EvidenceSHA256) &&
		validDigest(i.PlanSHA256) && validDigest(i.InventorySHA256) && validDigest(i.VersionManifestSHA256) &&
		validDigest(i.WriterTrustSHA256) && validDigest(i.ReviewerTrustSHA256) && i.WriterTrustSHA256 != i.ReviewerTrustSHA256
}

func sameTerminalPhotoErasure(a, b *TerminalPhotoErasureIntent) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// TerminalPhotoErasureGuard holds current owner and review
// authority. Its check must not acquire the protected store lock.
type TerminalPhotoErasureGuard interface {
	WithTerminalPhotoErasureAuthority(ctx context.Context, intent TerminalPhotoErasureIntent,
		apply func(context.Context, func(context.Context) error) error) error
}

// ReserveTerminalPhotoErasure seals the exact intent into the independent
// head. The signer does not obtain storage mutation credentials. An exact
// retry confirms durability and a different intent cannot replace it.
func (a *ProtectionAuthority) ReserveTerminalPhotoErasure(ctx context.Context, intent TerminalPhotoErasureIntent, guard TerminalPhotoErasureGuard) error {
	if ctx == nil || a == nil || a.journal == nil || a.store == nil || guard == nil ||
		a.journal.cohort != CohortUnusedDeliveryPhoto || !intent.Valid() {
		return ErrInvalid
	}
	if intent.Pin.JournalID != a.store.journalID || intent.Pin.JournalSHA256 != a.store.descriptor {
		return ErrCheckpointMismatch
	}
	var reserved bool
	err := guard.WithTerminalPhotoErasureAuthority(ctx, intent, func(held context.Context, check func(context.Context) error) error {
		if held == nil || check == nil {
			return ErrInvalid
		}
		return a.store.locked(held, true, func(ctx context.Context) error {
			if err := check(ctx); err != nil {
				return err
			}
			head, err := a.store.readHead()
			if err != nil {
				return err
			}
			if head.Reference != intent.Pin.Checkpoint || head.Checkpoint.Checkpoint.Cohort != CohortUnusedDeliveryPhoto {
				return ErrCheckpointMismatch
			}
			if head.TerminalPhotoErasure != nil {
				if *head.TerminalPhotoErasure != intent || head.TerminalPhotoVerification != nil {
					return ErrConflict
				}
			} else {
				if head.recoveryFenced() {
					return ErrConflict
				}
				for _, prior := range head.Checkpoint.Checkpoint.TerminalPhotos {
					if prior.AssetID == intent.Asset.AssetID {
						return ErrConflict
					}
				}
				if err := a.store.requireUnreservedHead(head.Reference); err != nil {
					return err
				}
			}
			inventory, err := a.journal.captureForCheckpoint(ctx, a.maxFiles)
			if err != nil {
				return err
			}
			if !inventoryMatchesPendingCheckpoint(inventory, head.Checkpoint.Checkpoint) {
				return ErrCheckpointMismatch
			}
			if err := check(ctx); err != nil {
				return err
			}
			if head.TerminalPhotoErasure == nil {
				head.TerminalPhotoErasure = &intent
				err = a.store.publishHead(head, a.key)
			} else {
				err = a.store.confirmHead(head)
			}
			if err == nil {
				reserved = true
			}
			return err
		})
	})
	if err != nil {
		return err
	}
	if !reserved {
		return ErrUnavailable
	}
	return ctx.Err()
}

// CheckTerminalPhotoErasure authenticates and confirms the exact independently
// reserved head. Use the ordinary pinned reads for all nonterminal paths.
func (s *CheckpointStore) CheckTerminalPhotoErasure(ctx context.Context, intent TerminalPhotoErasureIntent) error {
	return s.checkTerminalPhotoErasure(ctx, intent, false)
}

// CheckPendingTerminalPhotoErasure admits a deletion only while independent
// verification has yet to be sealed. Even an exact approved retry is fenced
// from the mutation role after the observation has been protected.
func (s *CheckpointStore) CheckPendingTerminalPhotoErasure(ctx context.Context, intent TerminalPhotoErasureIntent) error {
	return s.checkTerminalPhotoErasure(ctx, intent, true)
}

func (s *CheckpointStore) checkTerminalPhotoErasure(ctx context.Context, intent TerminalPhotoErasureIntent, pending bool) error {
	if ctx == nil || s == nil || !intent.Valid() {
		return ErrInvalid
	}
	if intent.Pin.JournalID != s.journalID || intent.Pin.JournalSHA256 != s.descriptor {
		return ErrCheckpointMismatch
	}
	return s.locked(ctx, false, func(context.Context) error {
		head, err := s.readHead()
		if err != nil {
			return err
		}
		if head.TerminalPhotoErasure == nil || *head.TerminalPhotoErasure != intent || pending && head.TerminalPhotoVerification != nil {
			return ErrCheckpointMismatch
		}
		return s.confirmHead(head)
	})
}
