//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"

	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/mediawriterfence"
)

type terminalPhotoErasureFiles struct {
	inventory, approval, publicKey, planFile string
}

func (f terminalPhotoErasureFiles) validate(cfg restoreConfig, inputs []string) error {
	paths := append(append([]string(nil), inputs...), f.approval, f.publicKey)
	if !originalRecoveryOutputPath(cfg, f.planFile) || f.planFile == f.inventory ||
		checkPhotoInventoryFile(cfg, f.inventory, paths) != nil {
		return errRestoreBlocked
	}
	for _, path := range paths {
		if f.planFile == path {
			return errRestoreBlocked
		}
	}
	return nil
}

type terminalPhotoReviewedInventory struct {
	files     terminalPhotoErasureFiles
	key       ed25519.PublicKey
	body      []byte
	file      os.FileInfo
	sum       [sha256.Size]byte
	sig       *mediawriterfence.TerminalPhotoErasureReview
	inventory media.TerminalPhotoInventory
}

func openTerminalPhotoReviewedInventory(ctx context.Context, source *photoPinnedSource, files terminalPhotoErasureFiles,
	scope mediawriterfence.TerminalPhotoScope, evidence terminalPhotoEvidenceDocument,
	fence *mediawriterfence.TerminalPhotoFence) (*terminalPhotoReviewedInventory, error) {
	key, err := readIndependentRecoveryFenceKey(source.pinnedSource, files.publicKey, nil)
	if err != nil {
		return nil, err
	}
	body, info, err := readPhotoHistoryInventory(files.inventory)
	if err != nil {
		return nil, err
	}
	var inspected terminalPhotoInventoryDocument
	if json.Unmarshal(body, &inspected) != nil || inspected.Format != terminalReferenceInventoryFormat ||
		inspected.Scope != scope || inspected.Evidence.ReferenceProof != media.TerminalPhotoReferenceProofVersion {
		return nil, errRestoreBlocked
	}
	canonical, err := json.Marshal(inspected)
	current, currentErr := json.Marshal(evidence)
	stored, storedErr := json.Marshal(inspected.Evidence)
	if err != nil || currentErr != nil || storedErr != nil || !bytes.Equal(canonical, body) || !bytes.Equal(current, stored) {
		return nil, errRestoreBlocked
	}
	sum := sha256.Sum256(body)
	sig, err := mediawriterfence.OpenTerminalPhotoErasureReview(ctx, files.approval, key, fence, hex.EncodeToString(sum[:]))
	if err != nil {
		return nil, err
	}
	return &terminalPhotoReviewedInventory{files: files, key: key, body: body, file: info, sum: sum, sig: sig, inventory: inspected.Inventory}, nil
}

func (r *terminalPhotoReviewedInventory) check(ctx context.Context, source *photoPinnedSource) error {
	key, err := readIndependentRecoveryFenceKey(source.pinnedSource, r.files.publicKey, nil)
	if err != nil || !bytes.Equal(key, r.key) {
		return errRestoreBlocked
	}
	body, info, err := readPhotoHistoryInventory(r.files.inventory)
	if err != nil || !os.SameFile(info, r.file) || !info.ModTime().Equal(r.file.ModTime()) ||
		info.Mode() != r.file.Mode() || sha256.Sum256(body) != r.sum {
		return errRestoreBlocked
	}
	return r.sig.Check(ctx)
}

type terminalPhotoPlanCounts struct {
	PayloadVersions int `json:"payload_versions"`
	DeleteMarkers   int `json:"delete_markers"`
}

const terminalPhotoErasurePlanFormat = "P4U_TERMINAL_PHOTO_ERASURE_PLAN_V1"

// An immutable report of the approved exact inventory and current provider
// view. Execution also requires protected owner and restore authorization.
type terminalPhotoErasurePlan struct {
	Format                 string                              `json:"format"`
	Scope                  mediawriterfence.TerminalPhotoScope `json:"scope"`
	VersionInventorySHA256 string                              `json:"version_inventory_sha256"`
	WriterFenceSHA256      string                              `json:"writer_fence_sha256"`
	ApprovalID             string                              `json:"approval_id"`
	ApprovalEnvelopeSHA256 string                              `json:"approval_envelope_sha256"`
	Original               terminalPhotoPlanCounts             `json:"original"`
	Processed              terminalPhotoPlanCounts             `json:"processed"`
}

func terminalPhotoCounts(inventory media.TerminalPhotoObjectInventory) terminalPhotoPlanCounts {
	var total terminalPhotoPlanCounts
	for _, version := range inventory.Versions {
		if version.DeleteMarker {
			total.DeleteMarkers++
		} else {
			total.PayloadVersions++
		}
	}
	return total
}

func (r *terminalPhotoReviewedInventory) plan() terminalPhotoErasurePlan {
	a := r.sig.Approval
	return terminalPhotoErasurePlan{
		Format: terminalPhotoErasurePlanFormat, Scope: a.Scope, VersionInventorySHA256: a.VersionInventorySHA256,
		WriterFenceSHA256: a.WriterFenceSHA256, ApprovalID: a.ApprovalID, ApprovalEnvelopeSHA256: r.sig.EnvelopeSHA256,
		Original: terminalPhotoCounts(r.inventory.Original), Processed: terminalPhotoCounts(r.inventory.Processed),
	}
}

func (r *terminalPhotoReviewedInventory) writePlan(ctx context.Context, cfg restoreConfig, check func(context.Context) error) (originalRecoveryResult, error) {
	expected := r.plan()
	plan, err := json.Marshal(expected)
	if err != nil || writeRecoveryEvidenceBytes(originalRecoveryConfig{source: cfg, scopeFile: r.files.planFile},
		plan, maxPhotoHistoryInventoryBytes, func() error { return check(ctx) }) != nil {
		return originalRecoveryResult{}, errRestoreBlocked
	}
	return originalRecoveryResult{Status: "TERMINAL_ERASURE_PLAN_WRITTEN", InventorySHA256: expected.VersionInventorySHA256,
		ProofSHA256: terminalPhotoDigest(plan)}, nil
}
