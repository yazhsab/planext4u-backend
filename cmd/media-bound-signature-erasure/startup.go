//go:build linux || darwin

package main

import (
	"context"
	"crypto/ed25519"
	"net/http"
	"time"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

type startupState struct {
	pin        mediaerasurejournal.RestorePin
	checkpoint media.SignatureRestoreCheckpoint
	namespace  media.S3SignatureOriginalConfig
	journal    *mediaerasurejournal.Directory
	store      *mediaerasurejournal.CheckpointStore
	client     *mediaerasurejournal.ProtectionClient
	verifier   ed25519.PublicKey
}

func openStartupState(ctx context.Context, cfg config, keys secrets) (*startupState, error) {
	pin, err := mediaerasurejournal.ReadRestorePin(cfg.pinFile)
	if err != nil {
		return nil, errWorkerUnavailable
	}
	namespace, err := cfg.providerConfig(pin)
	if err != nil {
		return nil, err
	}
	state := &startupState{pin: pin, namespace: namespace, verifier: keys.verifier}
	if err := state.open(ctx, cfg, keys); err != nil {
		state.close()
		return nil, err
	}
	return state, nil
}

func (s *startupState) open(ctx context.Context, cfg config, keys secrets) error {
	pin := s.pin
	var err error
	s.journal, err = mediaerasurejournal.OpenDirectory(ctx, cfg.journalDir, pin.JournalID, keys.journal)
	if err != nil {
		return errWorkerUnavailable
	}
	s.store, err = mediaerasurejournal.OpenCheckpointStore(ctx, cfg.checkpointDir, pin.JournalID, pin.JournalSHA256, keys.verifier)
	if err != nil {
		return errWorkerUnavailable
	}
	head, err := s.store.PinnedLatest(ctx, pin)
	if err != nil {
		return errWorkerUnavailable
	}
	inventory, err := s.journal.Reconcile(ctx, cfg.maxFiles, head, pin.Checkpoint, keys.verifier)
	if err != nil {
		return errWorkerUnavailable
	}
	for _, history := range inventory.Assets {
		a := history.Anchor
		if a.Scope.NamespaceID == pin.Scope.NamespaceID &&
			(a.Scope.TenantID != pin.Scope.TenantID || a.Scope.Country != pin.Scope.Country ||
				a.NamespaceSHA256 != pin.Scope.NamespaceSHA256) {
			return errWorkerUnavailable
		}
	}
	binding := s.namespace.Binding
	s.checkpoint = media.SignatureRestoreCheckpoint{
		SignatureRestoreScope: media.SignatureRestoreScope{TenantID: binding.TenantID, Country: binding.Country, NamespaceID: binding.GenerationID},
		JournalID:             uuid.MustParse(pin.JournalID), RestoreID: uuid.MustParse(pin.RestoreID),
		DescriptorSHA256: pin.Scope.NamespaceSHA256, JournalDescriptorSHA256: pin.JournalSHA256,
		Ref: pin.Checkpoint, InventorySHA256: inventory.SHA256,
	}
	if err := checkSocket(cfg.socket); err != nil {
		return err
	}
	s.client, err = mediaerasurejournal.NewProtectionClient(cfg.socket, keys.request, keys.verifier)
	if err != nil {
		return errWorkerUnavailable
	}
	return nil
}

func (s *startupState) checkPin(cfg config) error {
	current, err := mediaerasurejournal.ReadRestorePin(cfg.pinFile)
	if err != nil || current != s.pin {
		return errWorkerUnavailable
	}
	return nil
}

func (s *startupState) confirmStartup(ctx context.Context, cfg config) error {
	if err := s.checkPin(cfg); err != nil {
		return err
	}
	head, err := s.store.PinnedLatest(ctx, s.pin)
	if err != nil {
		return errWorkerUnavailable
	}
	inventory, err := s.journal.Reconcile(ctx, cfg.maxFiles, head, s.pin.Checkpoint, s.verifier)
	if err != nil || inventory.SHA256 != s.checkpoint.InventorySHA256 {
		return errWorkerUnavailable
	}
	if err := s.checkPin(cfg); err != nil {
		return err
	}
	if _, err := s.store.PinnedLatest(ctx, s.pin); err != nil {
		return errWorkerUnavailable
	}
	return checkSocket(cfg.socket)
}

func (s *startupState) close() {
	if s.client != nil {
		s.client.CloseIdleConnections()
	}
	if s.store != nil {
		_ = s.store.Close()
	}
	if s.journal != nil {
		_ = s.journal.Close()
	}
}

func openPurger(ctx context.Context, state *startupState, seal []byte) (media.BoundSignatureVersionPurger, error) {
	client := &http.Client{
		Timeout:       8 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	base, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(state.namespace.Binding.Region), awsconfig.WithHTTPClient(client))
	if err != nil {
		return nil, errWorkerUnavailable
	}
	purger, err := media.NewS3SignatureOriginalPurger(ctx, base, state.namespace, seal, state.journal, time.Now)
	if err != nil {
		return nil, errWorkerUnavailable
	}
	return purger, nil
}
