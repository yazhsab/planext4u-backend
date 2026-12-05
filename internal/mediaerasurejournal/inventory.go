package mediaerasurejournal

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"slices"
	"strings"
)

const MaxInventoryFiles = 16384

var (
	ErrInventoryLimit   = errors.New("media erasure journal inventory limit exceeded")
	ErrInventoryChanged = errors.New("media erasure journal changed during inventory")
	ErrIncomplete       = errors.New("media erasure journal contains unfinished receipt links")
)

type AssetHistory struct {
	Anchor    Anchor   `json:"anchor"`
	Approvals []Status `json:"approvals"`
}

// Inventory contains private metadata for an authorized restore operator.
// Assets sort by asset ID and approvals sort by policy revision within an
// asset. SHA256 covers every authenticated record and its exact index.
type Inventory struct {
	Cohort        Cohort         `json:"cohort,omitzero"`
	JournalID     string         `json:"journal_id"`
	SHA256        string         `json:"sha256"`
	Assets        []AssetHistory `json:"assets"`
	PendingCount  int            `json:"pending_count"`
	VerifiedCount int            `json:"verified_count"`
	commitments   []RecordCommitment
	physicalFiles int
}

// Capture validates the complete record graph on this mount within maxFiles,
// including physical entries and staging files. It rejects a detected change
// during the scan. The restore or signing authority must quiesce all journal
// writers separately for an authoritative snapshot.
func (d *Directory) Capture(ctx context.Context, maxFiles int) (Inventory, error) {
	return d.capture(ctx, maxFiles, RecordCommitment{})
}

// An authenticated recovery intent may temporarily leave its own approval
// index unlinked. The exact record remains in commitments, and only the
// private recovery CAS can inspect this partial state.
func (d *Directory) capture(ctx context.Context, maxFiles int, allowedApproval RecordCommitment) (Inventory, error) {
	if maxFiles < 1 || maxFiles > MaxInventoryFiles {
		return Inventory{}, ErrInvalid
	}
	if err := d.CheckMount(ctx); err != nil {
		return Inventory{}, err
	}
	before, err := d.inventoryNames(maxFiles)
	if err != nil {
		return Inventory{}, err
	}
	inventory, err := d.captureRecords(ctx, before, allowedApproval)
	if err != nil {
		return Inventory{}, err
	}
	after, err := d.inventoryNames(maxFiles)
	if err != nil {
		return Inventory{}, err
	}
	if !slices.Equal(before, after) {
		return Inventory{}, ErrInventoryChanged
	}
	if err := d.CheckMount(ctx); err != nil {
		return Inventory{}, err
	}
	inventory.physicalFiles = len(before)
	return inventory, nil
}

func (d *Directory) inventoryNames(maxFiles int) ([]string, error) {
	root, err := d.root.Open(".")
	if err != nil {
		return nil, ErrUnavailable
	}
	defer root.Close()
	names, err := root.Readdirnames(maxFiles + 1)
	if err != nil && err != io.EOF {
		return nil, ErrUnavailable
	}
	if len(names) > maxFiles {
		return nil, ErrInventoryLimit
	}
	slices.Sort(names)
	return names, nil
}

type inventoryRecords struct {
	anchors   map[string]*AssetHistory
	approvals map[string]string
	pending   []PendingReceipt
	verified  map[string]VerifiedReceipt
}

func (d *Directory) captureRecords(ctx context.Context, names []string, allowedApproval RecordCommitment) (Inventory, error) {
	records := inventoryRecords{
		anchors:   make(map[string]*AssetHistory),
		approvals: make(map[string]string),
		verified:  make(map[string]VerifiedReceipt),
	}
	commitments := make([]RecordCommitment, 0, len(names))
	identityFound := false
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return Inventory{}, err
		}
		switch {
		case name == mountName:
			identityFound = true
			continue
		case strings.HasPrefix(name, ".tmp-"):
			if !canonicalUUID(strings.TrimPrefix(name, ".tmp-")) {
				return Inventory{}, ErrIntegrity
			}
			// The publisher never links the staging name into the inventory.
			// Count it against the physical bound and validate its file type.
			info, err := d.root.Lstat(name)
			if err != nil {
				return Inventory{}, ErrInventoryChanged
			}
			if !privateFile(info) || info.Size() > maxRecordSize {
				return Inventory{}, ErrIntegrity
			}
			continue
		}
		sum, err := d.captureRecord(name, &records)
		if errors.Is(err, ErrNotFound) {
			return Inventory{}, ErrInventoryChanged
		}
		if err != nil {
			return Inventory{}, err
		}
		commitments = append(commitments, RecordCommitment{Index: name, SHA256: sum})
	}
	if !identityFound {
		return Inventory{}, ErrUnavailable
	}
	return records.link(ctx, d.id, commitments, allowedApproval, d.checkpointCohort())
}

func inventoryDigest(journalID string, commitments []RecordCommitment) string {
	return inventoryDigestForCohort(journalID, commitments, "")
}

func inventoryDigestForCohort(journalID string, commitments []RecordCommitment, cohort Cohort) string {
	domain := "p4u-media-erasure-inventory-v1"
	if cohort == CohortUnusedDeliveryPhoto {
		domain = "p4u-media-erasure-photo-inventory-v1"
	} else if cohort != "" {
		return ""
	}
	fingerprint := sha256.New()
	_, _ = io.WriteString(fingerprint, domain+"\n"+journalID+"\n")
	for _, record := range commitments {
		_, _ = io.WriteString(fingerprint, record.Index+" "+record.SHA256+"\n")
	}
	return hex.EncodeToString(fingerprint.Sum(nil))
}

func (d *Directory) captureRecord(name string, records *inventoryRecords) (string, error) {
	kind, index, separated := strings.Cut(name, "-")
	if !separated || !validDigest(index) {
		return "", ErrIntegrity
	}
	switch kind {
	case "anchor":
		var anchor Anchor
		sum, err := d.read(name, &anchor)
		if err != nil {
			return "", err
		}
		if !d.acceptsAnchor(anchor) || anchor != anchor.normalized() || anchorName(anchor.Scope.AssetID) != name {
			return "", ErrIntegrity
		}
		records.anchors[name] = &AssetHistory{Anchor: anchor}
		return sum, nil
	case "approval":
		var approval string
		sum, err := d.read(name, &approval)
		if err != nil {
			return "", err
		}
		if !changeIDFormat.MatchString(approval) {
			return "", ErrIntegrity
		}
		records.approvals[name] = approval
		return sum, nil
	case "pending":
		var receipt PendingReceipt
		sum, err := d.read(name, &receipt.Pending)
		if err != nil {
			return "", err
		}
		pending := receipt.Pending
		if !pending.valid() || !d.acceptsAnchor(pending.Anchor) || pending != pending.normalized() || receiptName(pending.Lookup(), "pending") != name {
			return "", ErrIntegrity
		}
		receipt.SHA256 = sum
		records.pending = append(records.pending, receipt)
		return sum, nil
	case "verified":
		var receipt VerifiedReceipt
		sum, err := d.read(name, &receipt.Verified)
		if err != nil {
			return "", err
		}
		verified := receipt.Verified
		if !verified.valid() || verified != verified.normalized() || receiptName(verified.Lookup, "verified") != name {
			return "", ErrIntegrity
		}
		receipt.SHA256 = sum
		records.verified[name] = receipt
		return sum, nil
	default:
		return "", ErrIntegrity
	}
}

func (records *inventoryRecords) link(ctx context.Context, journalID string, commitments []RecordCommitment, allowedApproval RecordCommitment, cohort Cohort) (Inventory, error) {
	result := Inventory{
		Cohort: cohort, JournalID: journalID, SHA256: inventoryDigestForCohort(journalID, commitments, cohort), commitments: commitments,
		Assets: make([]AssetHistory, 0, len(records.anchors)), PendingCount: len(records.pending),
	}
	for _, pending := range records.pending {
		if err := ctx.Err(); err != nil {
			return Inventory{}, err
		}
		value := pending.Pending
		asset := value.Anchor.Scope.AssetID
		history, present := records.anchors[anchorName(asset)]
		approvalIndex := approvalName(asset, value.PolicyRevision)
		approval, approved := records.approvals[approvalIndex]
		if !present || !approved {
			return Inventory{}, ErrIncomplete
		}
		if history.Anchor != value.Anchor || approval != value.ApprovalChangeID {
			return Inventory{}, ErrIntegrity
		}
		delete(records.approvals, approvalIndex)
		status := Status{Pending: pending}
		verifiedIndex := receiptName(value.Lookup(), "verified")
		if receipt, ok := records.verified[verifiedIndex]; ok {
			if !receipt.Verified.matches(pending) {
				return Inventory{}, ErrIntegrity
			}
			delete(records.verified, verifiedIndex)
			status.Verified = &receipt
			result.VerifiedCount++
		}
		history.Approvals = append(history.Approvals, status)
	}
	if allowedApproval.Index != "" && len(records.approvals) == 1 {
		if change, found := records.approvals[allowedApproval.Index]; found && approvalCommitmentDigest(change) == allowedApproval.SHA256 {
			delete(records.approvals, allowedApproval.Index)
		}
	}
	if len(records.approvals) != 0 || len(records.verified) != 0 {
		return Inventory{}, ErrIncomplete
	}
	for _, history := range records.anchors {
		if len(history.Approvals) == 0 {
			return Inventory{}, ErrIncomplete
		}
		slices.SortFunc(history.Approvals, func(a, b Status) int {
			return cmp.Compare(a.Pending.Pending.PolicyRevision, b.Pending.Pending.PolicyRevision)
		})
		result.Assets = append(result.Assets, *history)
	}
	slices.SortFunc(result.Assets, func(a, b AssetHistory) int {
		return strings.Compare(a.Anchor.Scope.AssetID, b.Anchor.Scope.AssetID)
	})
	return result, nil
}
