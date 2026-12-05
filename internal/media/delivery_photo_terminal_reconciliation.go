//go:build linux || darwin

package media

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

// ReconcileTerminalPhotoRestore records the authenticated absence proof only
// when the restored owner still contains the exact closed, unreferenced grant.
// It requires no provider credentials and cannot release a restore.
func ReconcileTerminalPhotoRestore(ctx context.Context, pool *pgxpool.Pool, store *mediaerasurejournal.CheckpointStore,
	intent mediaerasurejournal.TerminalPhotoErasureIntent, evidence TerminalPhotoEvidenceDocument, receiptSHA256 string,
	checkSource func(context.Context) error) (mediaerasurejournal.TerminalPhotoErasureVerification, error) {
	var proof mediaerasurejournal.TerminalPhotoErasureVerification
	if store == nil || checkSource == nil {
		return proof, ErrInvalidRequest
	}
	err := withTerminalPhotoRestoreOwner(ctx, pool, intent, evidence, receiptSHA256, func(ctx context.Context, tx pgx.Tx) error {
		verifySource := func() (mediaerasurejournal.TerminalPhotoErasureVerification, error) {
			if err := checkSource(ctx); err != nil {
				return mediaerasurejournal.TerminalPhotoErasureVerification{}, err
			}
			observed, err := store.ReadTerminalPhotoErasureVerification(ctx, intent)
			if err != nil || !validTerminalRestoreObservation(observed, evidence, receiptSHA256) {
				return mediaerasurejournal.TerminalPhotoErasureVerification{}, ErrDependency
			}
			return observed, nil
		}
		var err error
		proof, err = verifySource()
		if err != nil {
			return err
		}
		args := terminalRestoreReceiptArgs(intent, evidence.Grant, proof)
		if err := writeTerminalRestoreReceipt(ctx, tx, args, false); err != nil {
			return err
		}
		if err := checkExactTerminalRestoreReceipt(ctx, tx, args); err != nil {
			return err
		}
		if again, err := verifySource(); err != nil || again != proof || tx.Commit(ctx) != nil {
			return ErrDependency
		}
		return nil
	})
	if err != nil {
		return mediaerasurejournal.TerminalPhotoErasureVerification{}, err
	}
	return proof, nil
}

// AdoptTerminalPhotoRestore advances only the protected checkpoint. Hold the
// restored owner scope until the registry and the complete signed receipt set
// have been checked. The successor still requires ordinary owner reconciliation
// and independently mounted startup admission.
func AdoptTerminalPhotoRestore(ctx context.Context, pool *pgxpool.Pool, authority *mediaerasurejournal.ProtectionAuthority,
	intent mediaerasurejournal.TerminalPhotoErasureIntent, evidence TerminalPhotoEvidenceDocument, receiptSHA256, successorID string,
	checkSource func(context.Context) error) (mediaerasurejournal.RestorePin, error) {
	var successor mediaerasurejournal.RestorePin
	if authority == nil || checkSource == nil {
		return successor, ErrInvalidRequest
	}
	err := withTerminalPhotoRestoreOwner(ctx, pool, intent, evidence, receiptSHA256, func(ctx context.Context, tx pgx.Tx) error {
		pin, err := authority.AdoptTerminalPhotoErasure(ctx, intent, successorID,
			func(ctx context.Context, proof mediaerasurejournal.TerminalPhotoErasureVerification, receipts string) error {
				if !validTerminalRestoreObservation(proof, evidence, receiptSHA256) || checkSource(ctx) != nil {
					return ErrDependency
				}
				if err := checkExactTerminalRestoreReceipt(ctx, tx, terminalRestoreReceiptArgs(intent, evidence.Grant, proof)); err != nil {
					return err
				}
				return photoTerminalReceiptsReady(ctx, tx, intent.Pin.Scope, receipts)
			})
		successor = pin
		return err
	})
	if err != nil {
		return mediaerasurejournal.RestorePin{}, err
	}
	return successor, nil
}

func withTerminalPhotoRestoreOwner(ctx context.Context, pool *pgxpool.Pool, intent mediaerasurejournal.TerminalPhotoErasureIntent,
	evidence TerminalPhotoEvidenceDocument, receiptSHA256 string, work func(context.Context, pgx.Tx) error) error {
	return withTerminalPhotoRestoreTransaction(ctx, pool, intent, evidence, receiptSHA256, func(ctx context.Context, tx pgx.Tx) error {
		current, err := lockUnreferencedTerminalPhotoEvidence(ctx, tx, evidence.Request, true)
		if err != nil || terminalPhotoJSONSHA256(TerminalPhotoEvidenceDocument{evidence.Request, current, TerminalPhotoReferenceProofVersion}) != intent.EvidenceSHA256 {
			return ErrVersionPurgeBlocked
		}
		return work(ctx, tx)
	})
}

func withTerminalPhotoRestoreTransaction(ctx context.Context, pool *pgxpool.Pool, intent mediaerasurejournal.TerminalPhotoErasureIntent,
	evidence TerminalPhotoEvidenceDocument, receiptSHA256 string, work func(context.Context, pgx.Tx) error) error {
	r, grant := evidence.Request, evidence.Grant
	asset := mediaerasurejournal.Scope{TenantID: r.TenantID.String(), Country: "IN",
		SubjectID: grant.OwnerID, AssetID: r.AssetID.String(), NamespaceID: r.NamespaceID.String()}
	if ctx == nil || pool == nil || !intent.Valid() ||
		intent.Asset != asset || intent.Pin.Scope.NamespaceSHA256 != r.DescriptorSHA256 ||
		evidence.ReferenceProof != TerminalPhotoReferenceProofVersion || terminalPhotoJSONSHA256(evidence) != intent.EvidenceSHA256 ||
		!validSignaturePurgeDigest(receiptSHA256) {
		return ErrInvalidRequest
	}
	if _, _, err := grant.ObjectKeys(r); err != nil {
		return err
	}
	return withPhotoRestoreOwnerTransaction(ctx, pool, work)
}

func withPhotoRestoreOwnerTransaction(ctx context.Context, pool *pgxpool.Pool, work func(context.Context, pgx.Tx) error) error {
	ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return ErrDependency
	}
	defer func() {
		cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer stop()
		_ = tx.Rollback(cleanup)
	}()
	if _, err := tx.Exec(ctx, `SET LOCAL search_path=pg_catalog; SET LOCAL lock_timeout='3s'; SET LOCAL statement_timeout='10s'`); err != nil {
		return ErrDependency
	}
	return work(ctx, tx)
}

func validTerminalRestoreObservation(proof mediaerasurejournal.TerminalPhotoErasureVerification, evidence TerminalPhotoEvidenceDocument, receiptSHA256 string) bool {
	return proof.ReceiptSHA256 == receiptSHA256 && !proof.ObservedAt.Before(evidence.Request.CutoffAt) &&
		proof.EmptyInventorySHA256 == emptyTerminalPhotoInventorySHA256()
}

func emptyTerminalPhotoInventorySHA256() string {
	part := TerminalPhotoObjectInventory{Versions: []PhotoRecoveryVersion{}}
	return (TerminalPhotoInventory{Original: part, Processed: part}).ManifestSHA256()
}

func terminalRestoreReceiptArgs(intent mediaerasurejournal.TerminalPhotoErasureIntent, grant TerminalPhotoEvidence,
	proof mediaerasurejournal.TerminalPhotoErasureVerification) []any {
	asset := intent.Asset
	return []any{asset.AssetID, asset.TenantID, asset.Country, asset.NamespaceID, grant.OwnerID, grant.TaskID,
		intent.Pin.RestoreID, intent.Pin.Checkpoint.SHA256, intent.EvidenceSHA256, proof.SHA256(),
		string(grant.State), grant.Revision, grant.ClosedAt, proof.ObservedAt.Truncate(time.Microsecond)}
}

func writeTerminalRestoreReceipt(ctx context.Context, tx pgx.Tx, args []any, replayed bool) error {
	// The established reconciliation path also runs on schema 27.
	query := `INSERT INTO media.terminal_photo_restore_reconciliations
		(asset_id,tenant_id,country,namespace_id,owner_id,task_id,restore_id,checkpoint_sha256,evidence_sha256,
		 verification_sha256,terminal_state,asset_revision,closed_at,provider_observed_at)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14) ON CONFLICT(asset_id) DO NOTHING`
	if replayed {
		query = `INSERT INTO media.terminal_photo_restore_reconciliations
			(asset_id,tenant_id,country,namespace_id,owner_id,task_id,restore_id,checkpoint_sha256,evidence_sha256,
			 verification_sha256,terminal_state,asset_revision,closed_at,provider_observed_at,replayed_at)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,clock_timestamp())`
	}
	if _, err := tx.Exec(ctx, query, args...); err != nil {
		return ErrDependency
	}
	return nil
}

func checkExactTerminalRestoreReceipt(ctx context.Context, tx pgx.Tx, args []any) error {
	var matches bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM media.terminal_photo_restore_reconciliations
		WHERE (asset_id,tenant_id,country,namespace_id,owner_id,task_id,restore_id,checkpoint_sha256,evidence_sha256,
			verification_sha256,terminal_state,asset_revision,closed_at,provider_observed_at)
		=($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14))`, args...).Scan(&matches)
	if err != nil || !matches {
		return ErrDependency
	}
	return nil
}
