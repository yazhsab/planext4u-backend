//go:build linux || darwin

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

// Adoption removes only the signed completion fence after the owner has
// reconciled the exact receipt under the independently provisioned pin.
func runAdoptRecovery(ctx context.Context, value func(string) string, source *pinnedSource, plan restorePlan, output, diagnostics io.Writer) int {
	signer, err := loadRecoverySigner(value, source.config)
	if err != nil {
		fmt.Fprintln(diagnostics, "invalid independent recovery signing credential")
		return 2
	}
	defer clear(signer)
	authority, err := mediaerasurejournal.NewProtectionAuthority(source.journal, source.store, source.config.maxFiles, signer)
	if err != nil {
		fmt.Fprintln(diagnostics, "independent checkpoint recovery unavailable")
		return 1
	}
	owner, err := openScratchOwner(ctx, source.config)
	if err != nil {
		fmt.Fprintln(diagnostics, "restored owner database unavailable")
		return 1
	}
	defer owner.close()
	guard := reconciledRecoveryGuard{source: source, owner: owner}
	if err := authority.AdoptVerifiedRecoveryCompletion(ctx, plan.pin, guard); err != nil {
		fmt.Fprintln(diagnostics, "recovery adoption blocked; keep the serving gate closed")
		return 1
	}
	if err := json.NewEncoder(output).Encode(plan.result("ADOPTED")); err != nil {
		return 1
	}
	return 0
}

type reconciledRecoveryGuard struct {
	source *pinnedSource
	owner  *pgOwner
}

func (guard reconciledRecoveryGuard) CheckRecoveryPin(ctx context.Context, pin restorePin) error {
	if pin != guard.source.pin {
		return errRestoreBlocked
	}
	return guard.source.checkRecoveryPin(ctx)
}

func (guard reconciledRecoveryGuard) WithReconciledRecoverySuccessor(ctx context.Context, pin restorePin, inventory, verifiedSHA string, apply func(context.Context) error) error {
	if !pin.Valid() || !validSHA(inventory) || !validSHA(verifiedSHA) || apply == nil || guard.CheckRecoveryPin(ctx, pin) != nil {
		return errRestoreBlocked
	}
	return guard.owner.withReadOnlyRecoveryScope(ctx, pin, func(ctx context.Context, tx pgx.Tx) error {
		var reconciled bool
		args := append(restoreCheckpointArgs(pin, inventory), verifiedSHA)
		err := tx.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM media.bound_delivery_signature_restore_sessions r
			JOIN media.bound_delivery_signature_restore_items i USING (tenant_id,country,namespace_id,restore_id)
			JOIN media.assets a ON a.id=i.asset_id AND a.tenant_id=i.tenant_id AND a.country=i.country AND a.owner_id=i.owner_id::text
			WHERE (r.tenant_id,r.country,r.namespace_id,r.descriptor_sha256,r.journal_id,r.journal_descriptor_sha256,
			       r.generation,r.checkpoint_sha256,r.inventory_sha256,r.restore_id)
			      =($1::uuid,$2,$3::uuid,$4,$5::uuid,$6,$7::bigint,$8,$9,$10::uuid)
			  AND i.verified_sha256=$11 AND i.tombstoned_at=a.updated_at
			  AND (a.purpose,a.status,a.lifecycle_state,a.version,a.resource_id)=('DELIVERY_SIGNATURE','DELETED','DELETED',4,i.task_id::text)
			  AND i.current_provider_sha256 IS NOT NULL AND i.provider_observed_at>=r.started_at
			  AND media.bound_delivery_signature_restore_mapping_matches(r)
			  AND NOT EXISTS (SELECT 1 FROM media.bound_delivery_signature_restore_sessions newer
			      WHERE (newer.tenant_id,newer.country,newer.namespace_id)=(r.tenant_id,r.country,r.namespace_id) AND newer.run_order>r.run_order)
			  AND (SELECT count(*) FROM pg_trigger WHERE tgenabled='A'
			      AND tgfoid='media.protect_bound_delivery_signature_restore_history()'::regprocedure)=4
		)`, args...).Scan(&reconciled)
		if err != nil || !reconciled {
			return errRestoreBlocked
		}
		if guard.CheckRecoveryPin(ctx, pin) != nil || apply(ctx) != nil {
			return errRestoreBlocked
		}
		return guard.CheckRecoveryPin(ctx, pin)
	})
}
