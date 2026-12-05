package mediaerasurejournal

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"

	"github.com/google/uuid"
)

const (
	mountName     = "journal.identity"
	format        = "p4u-media-erasure-journal-v1"
	maxRecordSize = 4096
)

type mountIdentity struct {
	JournalID string `json:"journal_id"`
	Format    string `json:"format"`
}

// Directory retains authenticated records on a pre-provisioned independent
// filesystem. Its writer never replaces or removes published records. The
// deployment must prevent other principals from changing published records
// and retain the mount and key separately from data being restored.
type Directory struct {
	root   *os.Root
	path   string
	id     string
	cohort Cohort
	aead   cipher.AEAD
}

var _ Journal = (*Directory)(nil)

// ProvisionDirectory stamps an existing, private, empty mount with its
// independent identity. Provision is an explicit operator action for a new
// journal. OpenDirectory never initializes a missing mount or marker.
func ProvisionDirectory(ctx context.Context, path, journalID string, key []byte) error {
	return provisionDirectoryForCohort(ctx, path, journalID, key, CohortUnusedDeliverySignature)
}

func provisionDirectoryForCohort(ctx context.Context, path, journalID string, key []byte, cohort Cohort) error {
	directory, err := newDirectoryForCohort(path, journalID, key, cohort)
	if err != nil {
		return err
	}
	defer directory.Close()
	if err := directory.checkDirectory(ctx); err != nil {
		return err
	}
	identity := mountIdentity{JournalID: directory.id, Format: directory.journalFormat()}
	var existing mountIdentity
	_, err = directory.read(mountName, &existing)
	if err == nil {
		if existing != identity {
			return ErrIntegrity
		}
		if err := directory.put(mountName, identity); err != nil {
			return err
		}
		return directory.CheckMount(ctx)
	}
	if !errors.Is(err, ErrNotFound) {
		return err
	}

	root, err := directory.root.Open(".")
	if err != nil {
		return ErrUnavailable
	}
	entries, err := root.Readdirnames(1)
	_ = root.Close()
	if err != io.EOF || len(entries) != 0 {
		return ErrConflict
	}
	if err := directory.put(mountName, identity); err != nil {
		return err
	}
	return directory.CheckMount(ctx)
}

// OpenDirectory opens only the expected authenticated mount. A successful
// open says nothing about journal completeness or latest receipt generation.
func OpenDirectory(ctx context.Context, path, journalID string, key []byte) (*Directory, error) {
	return openDirectoryForCohort(ctx, path, journalID, key, CohortUnusedDeliverySignature)
}

func openDirectoryForCohort(ctx context.Context, path, journalID string, key []byte, cohort Cohort) (*Directory, error) {
	directory, err := newDirectoryForCohort(path, journalID, key, cohort)
	if err != nil {
		return nil, err
	}
	if err := directory.CheckMount(ctx); err != nil {
		_ = directory.Close()
		return nil, err
	}
	return directory, nil
}

func openDirectory(path, journalID string, key []byte) (*Directory, error) {
	return newDirectoryForCohort(path, journalID, key, CohortUnusedDeliverySignature)
}

func newDirectoryForCohort(path, journalID string, key []byte, cohort Cohort) (*Directory, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || !canonicalUUID(journalID) || len(key) != 32 {
		return nil, ErrInvalid
	}
	if cohort != CohortUnusedDeliverySignature && cohort != CohortUnusedDeliveryPhoto {
		return nil, ErrInvalid
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, ErrInvalid
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, ErrInvalid
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, ErrUnavailable
	}
	return &Directory{root: root, path: path, id: journalID, aead: aead, cohort: cohort}, nil
}

func (d *Directory) Close() error { return d.root.Close() }

// JournalID returns the identity that OpenDirectory checked against the
// provisioned mount. CheckMount verifies the current mount on subsequent use.
func (d *Directory) JournalID() string { return d.id }

func (d *Directory) checkDirectory(ctx context.Context) error {
	if ctx == nil {
		return ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if d == nil || d.root == nil || d.aead == nil {
		return ErrUnavailable
	}
	current, err := os.Lstat(d.path)
	if err != nil || !current.IsDir() || current.Mode().Perm() != 0o700 {
		return ErrUnavailable
	}
	pinned, err := d.root.Stat(".")
	if err != nil || !os.SameFile(current, pinned) {
		return ErrUnavailable
	}
	return nil
}

// CheckMount verifies storage identity and availability. It does not prove
// that history is complete, fresh, or clear for serving after a restore.
func (d *Directory) CheckMount(ctx context.Context) error {
	if err := d.checkDirectory(ctx); err != nil {
		return err
	}
	var identity mountIdentity
	_, err := d.read(mountName, &identity)
	if errors.Is(err, ErrNotFound) {
		return ErrUnavailable
	}
	if err != nil {
		return err
	}
	if identity != (mountIdentity{JournalID: d.id, Format: d.journalFormat()}) {
		return ErrIntegrity
	}
	return ctx.Err()
}

func anchorName(assetID string) string {
	return "anchor-" + digest([]byte(assetID))
}

func receiptName(lookup Lookup, phase string) string {
	// Include neither scope nor namespace in the index. A conflicting scope
	// may not fork the same global asset and approval into a separate file.
	return phase + "-" + digest([]byte(lookup.Scope.AssetID+"\n"+lookup.ApprovalChangeID))
}

func approvalName(assetID string, revision int64) string {
	return "approval-" + digest([]byte(assetID+"\n"+strconv.FormatInt(revision, 10)))
}

func (d *Directory) associatedData(name string) []byte {
	return []byte(d.journalFormat() + "\n" + d.id + "\n" + name)
}

func privateFile(info os.FileInfo) bool {
	return info.Mode().IsRegular() && (info.Mode().Perm() == 0o600 || info.Mode().Perm() == 0o400)
}

// readRaw verifies record size and protection before opening the pinned file,
// and binds its ciphertext to the exact mounted journal and record name.
func (d *Directory) readRaw(name string) ([]byte, error) {
	info, err := d.root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, ErrUnavailable
	}
	if !privateFile(info) || info.Size() <= int64(d.aead.Overhead()) || info.Size() > maxRecordSize {
		return nil, ErrIntegrity
	}
	f, err := d.root.Open(name)
	if err != nil {
		return nil, ErrUnavailable
	}
	defer f.Close()
	actual, err := f.Stat()
	if err != nil || !privateFile(actual) || !os.SameFile(info, actual) {
		return nil, ErrIntegrity
	}
	sealed, err := io.ReadAll(io.LimitReader(f, maxRecordSize+1))
	if err != nil {
		return nil, ErrUnavailable
	}
	if int64(len(sealed)) != info.Size() || len(sealed) > maxRecordSize {
		return nil, ErrIntegrity
	}
	data, err := d.aead.Open(nil, nil, sealed, d.associatedData(name))
	if err != nil {
		return nil, ErrIntegrity
	}
	return data, nil
}

func (d *Directory) read(name string, target any) (string, error) {
	data, err := d.readRaw(name)
	if err != nil {
		return "", err
	}
	if json.Unmarshal(data, target) != nil {
		return "", ErrIntegrity
	}
	canonical, err := json.Marshal(target)
	if err != nil || !bytes.Equal(data, canonical) {
		return "", ErrIntegrity
	}
	return digest(data), nil
}

// publish creates a new hard link to a fully synced temporary file. It never
// removes a published file. A competing writer may win the link.
func (d *Directory) publish(name string, sealed []byte) error {
	temporary := ".tmp-" + uuid.NewString()
	f, err := d.root.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return ErrUnavailable
	}
	defer func() {
		_ = f.Close()
		_ = d.root.Remove(temporary)
	}()
	if _, err = f.Write(sealed); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return ErrUnavailable
	}
	if err := d.root.Link(temporary, name); err != nil && !errors.Is(err, os.ErrExist) {
		return ErrUnavailable
	}
	return nil
}

func (d *Directory) put(name string, value any) error {
	data, err := json.Marshal(value)
	if err != nil || len(data)+d.aead.Overhead() > maxRecordSize {
		return ErrInvalid
	}
	_, err = d.root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		if err := d.publish(name, d.aead.Seal(nil, nil, data, d.associatedData(name))); err != nil {
			return err
		}
	} else if err != nil {
		return ErrUnavailable
	}

	// Sync even on a retry, which may follow interruption after the link but
	// before the original writer synced the directory.
	if err := d.syncDirectory(); err != nil {
		return err
	}
	stored, err := d.readRaw(name)
	if errors.Is(err, ErrNotFound) {
		return ErrUnavailable
	}
	if err != nil {
		return err
	}
	if !bytes.Equal(data, stored) {
		return ErrConflict
	}
	return nil
}

func (d *Directory) syncDirectory() error {
	return syncRoot(d.root)
}

func syncRoot(root *os.Root) error {
	dir, err := root.Open(".")
	if err != nil {
		return ErrUnavailable
	}
	defer dir.Close()
	if dir.Sync() != nil {
		return ErrUnavailable
	}
	return nil
}

func (d *Directory) readStatus(lookup Lookup) (Status, error) {
	// Read in reverse publish order so a concurrent append cannot make a
	// valid linked record appear to precede its prerequisite.
	var verified VerifiedReceipt
	var pending PendingReceipt
	var anchor Anchor
	var verifiedErr, pendingErr, anchorErr error
	verified.SHA256, verifiedErr = d.read(receiptName(lookup, "verified"), &verified.Verified)
	if verifiedErr != nil && !errors.Is(verifiedErr, ErrNotFound) {
		return Status{}, verifiedErr
	}
	pending.SHA256, pendingErr = d.read(receiptName(lookup, "pending"), &pending.Pending)
	if pendingErr != nil && !errors.Is(pendingErr, ErrNotFound) {
		return Status{}, pendingErr
	}
	_, anchorErr = d.read(anchorName(lookup.Scope.AssetID), &anchor)
	if anchorErr != nil && !errors.Is(anchorErr, ErrNotFound) {
		return Status{}, anchorErr
	}
	if anchorErr == nil {
		if !d.acceptsAnchor(anchor) || anchor != anchor.normalized() {
			return Status{}, ErrIntegrity
		}
		if anchor.Scope != lookup.Scope {
			return Status{}, ErrConflict
		}
	}
	if pendingErr != nil {
		if verifiedErr == nil {
			return Status{}, ErrIntegrity
		}
		return Status{}, ErrNotFound
	}
	if anchorErr != nil || pending.Pending.Anchor != anchor || !pending.Pending.valid() ||
		pending.Pending != pending.Pending.normalized() || pending.Pending.Lookup() != lookup {
		return Status{}, ErrIntegrity
	}
	var approval string
	_, err := d.read(approvalName(lookup.Scope.AssetID, pending.Pending.PolicyRevision), &approval)
	if errors.Is(err, ErrNotFound) || err == nil && approval != lookup.ApprovalChangeID {
		return Status{}, ErrIntegrity
	}
	if err != nil {
		return Status{}, err
	}
	status := Status{Pending: pending}
	if verifiedErr == nil {
		if !verified.Verified.valid() || verified.Verified != verified.Verified.normalized() || !verified.Verified.matches(pending) {
			return Status{}, ErrIntegrity
		}
		status.Verified = &verified
	}
	return status, nil
}

func (d *Directory) Read(ctx context.Context, lookup Lookup) (Status, error) {
	if !lookup.valid() {
		return Status{}, ErrInvalid
	}
	if err := d.CheckMount(ctx); err != nil {
		return Status{}, err
	}
	status, err := d.readStatus(lookup)
	if err == nil || errors.Is(err, ErrNotFound) {
		if mountErr := d.CheckMount(ctx); mountErr != nil {
			return Status{}, mountErr
		}
	}
	return status, err
}

func (d *Directory) AppendPending(ctx context.Context, pending Pending) (PendingReceipt, error) {
	pending = pending.normalized()
	if !pending.valid() || !d.acceptsAnchor(pending.Anchor) {
		return PendingReceipt{}, ErrInvalid
	}
	lookup := pending.Lookup()
	status, err := d.Read(ctx, lookup)
	if err == nil && status.Pending.Pending != pending {
		return PendingReceipt{}, ErrConflict
	}
	if err != nil && !errors.Is(err, ErrNotFound) {
		return PendingReceipt{}, err
	}
	if err := d.put(anchorName(lookup.Scope.AssetID), pending.Anchor); err != nil {
		return PendingReceipt{}, err
	}
	if err := ctx.Err(); err != nil {
		return PendingReceipt{}, err
	}
	if err := d.put(approvalName(lookup.Scope.AssetID, pending.PolicyRevision), pending.ApprovalChangeID); err != nil {
		return PendingReceipt{}, err
	}
	if err := d.put(receiptName(lookup, "pending"), pending); err != nil {
		return PendingReceipt{}, err
	}
	status, err = d.Read(ctx, lookup)
	if errors.Is(err, ErrNotFound) {
		return PendingReceipt{}, ErrIntegrity
	}
	return status.Pending, err
}

func (d *Directory) AppendVerified(ctx context.Context, verified Verified) (VerifiedReceipt, error) {
	verified = verified.normalized()
	if !verified.valid() {
		return VerifiedReceipt{}, ErrInvalid
	}
	status, err := d.Read(ctx, verified.Lookup)
	if errors.Is(err, ErrNotFound) {
		return VerifiedReceipt{}, ErrConflict
	}
	if err != nil {
		return VerifiedReceipt{}, err
	}
	if !verified.matches(status.Pending) || status.Verified != nil && status.Verified.Verified != verified {
		return VerifiedReceipt{}, ErrConflict
	}
	if err := d.put(receiptName(verified.Lookup, "verified"), verified); err != nil {
		return VerifiedReceipt{}, err
	}
	status, err = d.Read(ctx, verified.Lookup)
	if errors.Is(err, ErrNotFound) || err == nil && status.Verified == nil {
		return VerifiedReceipt{}, ErrIntegrity
	}
	if err != nil {
		return VerifiedReceipt{}, err
	}
	return *status.Verified, nil
}
