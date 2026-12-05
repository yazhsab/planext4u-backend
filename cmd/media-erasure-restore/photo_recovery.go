//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"

	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

func runPhotoPendingRecovery(ctx context.Context, value func(string) string, source *photoPinnedSource,
	output, diagnostic io.Writer, deps photoRestoreDependencies) int {
	sum := value("PENDING_RECEIPT_SHA256")
	if !validSHA(sum) || value("PROVIDER_ENABLED") != "true" {
		fmt.Fprintln(diagnostic, "an exact photo pending receipt and read-only provider are required")
		return 2
	}
	// Reuse the independent signer rules with the photo seal's distinct
	// configuration name. Neither credential may alias any journal secret.
	signerValue := func(name string) string {
		if name == "PROVIDER_BARRIER_SEAL_FILE" {
			return value("BARRIER_SEAL_FILE")
		}
		return value(name)
	}
	signer, err := loadRecoverySigner(signerValue, source.config)
	if err != nil {
		fmt.Fprintln(diagnostic, "invalid independent photo recovery signing credential")
		return 2
	}
	defer clear(signer)
	authority, err := mediaerasurejournal.NewProtectionAuthority(source.journal, source.store, source.config.maxFiles, signer)
	if err != nil {
		fmt.Fprintln(diagnostic, "independent photo recovery unavailable")
		return 1
	}
	pending, err := source.recoveryPhotoPending(ctx, sum)
	if err != nil {
		fmt.Fprintln(diagnostic, "photo pending receipt unavailable")
		return 1
	}
	binding, role, seal, cleanup, err := photoRestoreProviderConfig(value, source.pin, source.config)
	if err != nil {
		fmt.Fprintln(diagnostic, "invalid read-only photo provider configuration")
		return 2
	}
	defer cleanup()
	if deps.openDatabase == nil || deps.openProvider == nil {
		fmt.Fprintln(diagnostic, "photo recovery dependencies unavailable")
		return 1
	}
	pool, err := deps.openDatabase(ctx, source.config, value("DATABASE_LOGIN_ROLE"))
	if err != nil {
		fmt.Fprintln(diagnostic, "photo restore owner unavailable")
		return 1
	}
	defer pool.Close()
	check := func(ctx context.Context) error {
		if err := source.check(ctx); err != nil {
			return err
		}
		current, err := loadRecoverySigner(signerValue, source.config)
		defer clear(current)
		if err != nil || !bytes.Equal(current, signer) {
			return errRestoreBlocked
		}
		return nil
	}
	guard, err := media.NewBoundPhotoRecoveryQuarantine(pool, source.pin, pending, check)
	if err != nil {
		fmt.Fprintln(diagnostic, "photo restore quarantine unavailable")
		return 1
	}
	provider := &lazyPhotoRestoreProvider{binding: binding, role: role, seal: seal, open: deps.openProvider}
	request := mediaerasurejournal.PhotoVerifiedRecoveryRequest{Pin: source.pin, Lookup: pending.Pending.Lookup(), PendingSHA256: pending.SHA256}
	ref, err := authority.RecoverPhotoVerifiedReceipt(ctx, request, guard, provider)
	if err != nil {
		fmt.Fprintln(diagnostic, "photo receipt recovery blocked; owner release was not verified")
		return 1
	}
	if json.NewEncoder(output).Encode(recoveryResult{Status: quarantined, SuccessorCheckpoint: ref}) != nil {
		return 1
	}
	return 3
}

// Only the authority may accept an exact VERIFIED tail left after a lost
// acknowledgement. Normal restore planning still requires the exact latest
// pin and never uses this unsealed inventory projection.
func (s *photoPinnedSource) recoveryPhotoPending(ctx context.Context, sum string) (mediaerasurejournal.PendingReceipt, error) {
	if err := s.check(ctx); err != nil {
		return mediaerasurejournal.PendingReceipt{}, err
	}
	inventory, err := s.journal.Capture(ctx, s.config.maxFiles)
	if err != nil || inventory.Cohort != mediaerasurejournal.CohortUnusedDeliveryPhoto || inventory.JournalID != s.pin.JournalID {
		return mediaerasurejournal.PendingReceipt{}, errRestoreBlocked
	}
	for _, history := range inventory.Assets {
		a := history.Anchor
		if a.Scope.TenantID != s.pin.Scope.TenantID || a.Scope.Country != "IN" ||
			a.Scope.NamespaceID != s.pin.Scope.NamespaceID || a.NamespaceSHA256 != s.pin.Scope.NamespaceSHA256 {
			continue
		}
		if len(history.Approvals) > 0 {
			pending := history.Approvals[len(history.Approvals)-1].Pending
			if pending.SHA256 == sum && pending.Valid() {
				return pending, nil
			}
		}
	}
	return mediaerasurejournal.PendingReceipt{}, errRestoreBlocked
}
