//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
	"github.com/yazhsab/planext4u-backend/internal/mediawriterfence"
)

func (op originalRecoveryOperation) withProviderAuthorization(ctx context.Context, config originalRecoveryConfig,
	provider *awsRestoreProof, expected mediaerasurejournal.CheckpointRef,
	apply func(context.Context, media.SignatureOriginalRecoveryRequest, media.SignatureRestoreRecoveryDatabaseAuthorization, mediawriterfence.Scope) error) error {
	if ctx == nil || op.source == nil || op.lease == nil || provider == nil || apply == nil || config.change != op.request.Candidate.ApprovalChangeID ||
		config.asset.String() != op.request.Candidate.Anchor.Scope.AssetID || config.pendingHead != expected.SHA256 ||
		op.CheckRecoveryPin(ctx, op.request.Pin) != nil {
		return errRestoreBlocked
	}
	request, err := op.storageRequest(ctx, expected)
	if err != nil {
		return err
	}
	return op.lease.WithProviderRecoveryDatabaseAuthorization(ctx, request, expected, op.resolve,
		func(held context.Context, auth media.SignatureRestoreRecoveryDatabaseAuthorization) error {
			scope, err := op.fenceScope(config, provider.namespace, expected, auth)
			if err != nil || op.checkProviderAuthority(held, auth) != nil {
				return errRestoreBlocked
			}
			return apply(held, request, auth, scope)
		})
}

func (op originalRecoveryOperation) fenceScope(config originalRecoveryConfig, namespace media.S3SignatureOriginalConfig,
	expected mediaerasurejournal.CheckpointRef, auth media.SignatureRestoreRecoveryDatabaseAuthorization) (mediawriterfence.Scope, error) {
	pin, prior, pending := auth.Pin, auth.OriginalPending, auth.Pending
	anchor := pending.Pending.Anchor
	anchorSHA, err := mediaerasurejournal.AnchorDigest(anchor)
	priorAnchorSHA, priorErr := mediaerasurejournal.AnchorDigest(prior.Pending.Anchor)
	binding := namespace.Binding
	bindingSHA, bindingErr := binding.Fingerprint()
	policySHA, policyErr := media.SignatureOriginalRecoveryPolicyFingerprint(namespace)
	if err != nil || priorErr != nil || bindingErr != nil || policyErr != nil || !pin.Valid() || pin != op.request.Pin ||
		!prior.Valid() || prior.SHA256 != op.request.PriorPendingSHA256 || prior.Pending.Lookup() != op.request.PriorLookup ||
		!pending.Valid() || pending.Pending != op.request.Candidate || anchorSHA != priorAnchorSHA ||
		anchor.Scope.TenantID != pin.Scope.TenantID || anchor.Scope.Country != pin.Scope.Country ||
		anchor.Scope.NamespaceID != pin.Scope.NamespaceID || anchor.NamespaceSHA256 != pin.Scope.NamespaceSHA256 ||
		binding.TenantID.String() != pin.Scope.TenantID || binding.Country != pin.Scope.Country ||
		binding.GenerationID.String() != pin.Scope.NamespaceID || bindingSHA != pin.Scope.NamespaceSHA256 ||
		auth.Cutoff.IsZero() || auth.Cutoff.After(pending.Pending.CutoffAt) || auth.Cutoff.After(prior.Pending.CutoffAt) ||
		expected.Generation != pin.Checkpoint.Generation+1 || config.drain%time.Second != 0 {
		return mediawriterfence.Scope{}, errRestoreBlocked
	}
	key := binding.KeyPrefix + anchor.Scope.SubjectID + "/media/" + anchor.Scope.AssetID
	keyDigest := sha256.Sum256([]byte(key))
	scope := mediawriterfence.Scope{
		TenantID: pin.Scope.TenantID, Country: pin.Scope.Country, NamespaceID: pin.Scope.NamespaceID,
		ProviderBindingSHA256: bindingSHA, BucketPolicySHA256: policySHA,
		UploadRoleARN: namespace.UploadRoleARN, WorkerRoleARN: namespace.WorkerRoleARN, RecoveryRoleARN: namespace.RecoveryRoleARN,
		RestoreID: pin.RestoreID, SourceCheckpointSHA256: pin.Checkpoint.SHA256, SourceInventorySHA256: config.inventory,
		PendingCheckpointSHA256: expected.SHA256, ReservationSHA256: op.request.ReservationSHA256,
		AnchorSHA256: anchorSHA, ObjectKeySHA256: hex.EncodeToString(keyDigest[:]),
		OriginalPendingSHA256: prior.SHA256, PendingSHA256: pending.SHA256, DrainSeconds: int(config.drain / time.Second),
	}
	if !scope.Valid() {
		return mediawriterfence.Scope{}, errRestoreBlocked
	}
	return scope, nil
}

func (op originalRecoveryOperation) checkProviderAuthority(ctx context.Context, auth media.SignatureRestoreRecoveryDatabaseAuthorization) error {
	if auth.CheckDatabaseAuthority == nil || op.CheckRecoveryPin(ctx, auth.Pin) != nil ||
		auth.CheckDatabaseAuthority(ctx) != nil || op.CheckRecoveryPin(ctx, auth.Pin) != nil {
		return errRestoreBlocked
	}
	return nil
}

func (op originalRecoveryOperation) describeFence(ctx context.Context, config originalRecoveryConfig,
	provider *awsRestoreProof, expected mediaerasurejournal.CheckpointRef) error {
	return op.withProviderAuthorization(ctx, config, provider, expected,
		func(held context.Context, _ media.SignatureOriginalRecoveryRequest, auth media.SignatureRestoreRecoveryDatabaseAuthorization, scope mediawriterfence.Scope) error {
			return writeFenceScope(config, scope, func() error { return op.checkProviderAuthority(held, auth) })
		})
}

func (op originalRecoveryOperation) eraseOriginal(ctx context.Context, config originalRecoveryConfig,
	provider *awsRestoreProof, expected mediaerasurejournal.CheckpointRef) error {
	return op.withProviderAuthorization(ctx, config, provider, expected,
		func(held context.Context, request media.SignatureOriginalRecoveryRequest, auth media.SignatureRestoreRecoveryDatabaseAuthorization, scope mediawriterfence.Scope) error {
			key, err := op.readFenceKey(config.fenceKeyFile, provider.seal)
			if err != nil {
				return err
			}
			verifier, err := mediawriterfence.Open(held, config.fenceFile, key, scope, auth.AttemptSHA256, auth.LeaseUntil, time.Now)
			if err != nil {
				return err
			}
			check := func(ctx context.Context) error {
				if err := op.checkProviderAuthority(ctx, auth); err != nil {
					return err
				}
				current, err := readPrivateFile(config.fenceKeyFile, ed25519.PublicKeySize)
				if err != nil || !bytes.Equal(current, key) {
					return errRestoreBlocked
				}
				return verifier.Check(ctx, auth.AttemptSHA256, auth.LeaseUntil)
			}
			if err := check(held); err != nil {
				return err
			}
			startup, cancel := context.WithTimeout(held, 12*time.Second)
			defer cancel()
			base, err := provider.loadAWSConfig(startup)
			if err != nil || check(startup) != nil {
				return errRestoreBlocked
			}
			exclusive := heldOriginalProviderAuthority{request: request, authorization: media.SignatureOriginalRecoveryAuthorization{
				Pin: auth.Pin, OriginalPending: auth.OriginalPending, Pending: auth.Pending, Cutoff: auth.Cutoff, CheckExclusive: check,
			}}
			broker, err := media.NewS3SignatureOriginalRecoveryBroker(startup, base, provider.namespace, provider.readerARN, provider.seal, exclusive, time.Now)
			if err != nil {
				return err
			}
			_, err = broker.RecoverSignatureOriginal(held, request)
			return err
		})
}

func (op originalRecoveryOperation) readFenceKey(path string, seal []byte) (ed25519.PublicKey, error) {
	return readIndependentRecoveryFenceKey(op.source, path, seal)
}

func readIndependentRecoveryFenceKey(source *pinnedSource, path string, seal []byte) (ed25519.PublicKey, error) {
	if source == nil {
		return nil, errRestoreBlocked
	}
	physical, err := filepath.EvalSymlinks(path)
	if err != nil || physical != path {
		return nil, errRestoreBlocked
	}
	key, err := readPrivateFile(path, ed25519.PublicKeySize)
	if err != nil || len(key) != ed25519.PublicKeySize || bytes.Equal(key, source.verifier) || bytes.Equal(key, seal) ||
		checkpointSeedMatches(seal, key) || checkpointSeedMatches(source.verifier, key) {
		return nil, errRestoreBlocked
	}
	// A copied checkpoint seed is also forbidden in the broker's trust file.
	if checkpointSeedMatches(key, source.verifier) {
		return nil, errRestoreBlocked
	}
	journalKey, err := readPrivateFile(source.config.journalKeyFile, 32)
	defer clear(journalKey)
	if err != nil || len(journalKey) != 32 || bytes.Equal(key, journalKey) || checkpointSeedMatches(journalKey, key) {
		return nil, errRestoreBlocked
	}
	return ed25519.PublicKey(key), nil
}

// The database transaction is already held by the caller. The broker must
// use that exact authority without acquiring a second database connection.
type heldOriginalProviderAuthority struct {
	request       media.SignatureOriginalRecoveryRequest
	authorization media.SignatureOriginalRecoveryAuthorization
}

func (a heldOriginalProviderAuthority) WithExclusiveRecovery(ctx context.Context, request media.SignatureOriginalRecoveryRequest,
	apply func(context.Context, media.SignatureOriginalRecoveryAuthorization) error) error {
	if ctx == nil || request != a.request || apply == nil || a.authorization.CheckExclusive == nil || a.authorization.CheckExclusive(ctx) != nil {
		return media.ErrPrivateUploadWriteFenceRequired
	}
	return apply(ctx, a.authorization)
}

// Write the exact canonical scope without replacing another operation's
// file. An ambiguous acknowledgement may retry the same bytes.
func writeFenceScope(config originalRecoveryConfig, scope mediawriterfence.Scope, check func() error) error {
	if !scope.Valid() {
		return errRestoreBlocked
	}
	body, err := json.Marshal(scope)
	if err != nil {
		return errRestoreBlocked
	}
	return writeRecoveryFenceScopeBytes(config, body, check)
}

func writeRecoveryFenceScopeBytes(config originalRecoveryConfig, body []byte, check func() error) error {
	return writeRecoveryEvidenceBytes(config, body, 8<<10, check)
}

func writeRecoveryEvidenceBytes(config originalRecoveryConfig, body []byte, limit int, check func() error) error {
	parent, err := filepath.EvalSymlinks(filepath.Dir(config.scopeFile))
	if err != nil || check == nil || len(body) == 0 || len(body) > limit || !absolutePath(config.scopeFile) ||
		!originalRecoveryOutputPath(config.source, filepath.Join(parent, filepath.Base(config.scopeFile))) {
		return errRestoreBlocked
	}
	root, err := os.OpenRoot(parent)
	if err != nil {
		return errRestoreBlocked
	}
	defer root.Close()
	directory, err := root.Open(".")
	if err != nil {
		return errRestoreBlocked
	}
	defer directory.Close()
	temporary := ".p4u-recovery-evidence-" + uuid.NewString()
	file, err := root.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return errRestoreBlocked
	}
	defer root.Remove(temporary)
	if _, err = file.Write(body); err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil || check() != nil {
		return errRestoreBlocked
	}
	name := filepath.Base(config.scopeFile)
	if err := root.Link(temporary, name); err != nil && !errors.Is(err, os.ErrExist) {
		return errRestoreBlocked
	}
	if directory.Sync() != nil || check() != nil {
		return errRestoreBlocked
	}
	stored, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return errRestoreBlocked
	}
	defer stored.Close()
	info, err := stored.Stat()
	if err != nil || !privateFile(info, int64(len(body))) || info.Size() != int64(len(body)) {
		return errRestoreBlocked
	}
	data, err := io.ReadAll(io.LimitReader(stored, int64(len(body))+1))
	current, pathErr := os.Lstat(config.scopeFile)
	if err != nil || pathErr != nil || !os.SameFile(info, current) || !bytes.Equal(body, data) {
		return errRestoreBlocked
	}
	return nil
}
