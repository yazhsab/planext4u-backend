//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"time"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

type startupState struct {
	pin             mediaerasurejournal.RestorePin
	checkpoint      media.PhotoRestoreCheckpoint
	namespace       media.DeliveryPhotoStorageBinding
	journal         *mediaerasurejournal.Directory
	store           *mediaerasurejournal.CheckpointStore
	client          *mediaerasurejournal.ProtectionClient
	keys            secrets
	checkpointMount os.FileInfo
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
	state := &startupState{pin: pin, namespace: namespace, keys: keys}
	if err := state.open(ctx, cfg); err != nil {
		state.close()
		return nil, err
	}
	return state, nil
}

func (s *startupState) open(ctx context.Context, cfg config) error {
	var err error
	s.checkpointMount, err = os.Stat(cfg.checkpointDir)
	if err != nil || !privateDirectory(s.checkpointMount) {
		return errWorkerUnavailable
	}
	s.journal, err = mediaerasurejournal.OpenDeliveryPhotoDirectory(ctx, cfg.journalDir, s.pin.JournalID, s.keys.journal)
	if err != nil {
		return errWorkerUnavailable
	}
	s.store, err = mediaerasurejournal.OpenCheckpointStore(ctx, cfg.checkpointDir, s.pin.JournalID, s.pin.JournalSHA256, s.keys.verifier)
	if err != nil {
		return errWorkerUnavailable
	}
	plan, err := media.LoadBoundPhotoRestorePlan(ctx, s.pin, s.journal, s.store, s.keys.verifier, cfg.maxFiles)
	if err != nil {
		return errWorkerUnavailable
	}
	s.checkpoint = plan.Checkpoint()
	if err := s.checkPin(cfg); err != nil {
		return err
	}
	s.client, err = mediaerasurejournal.NewProtectionClient(cfg.socket, s.keys.request, s.keys.verifier)
	if err != nil {
		return errWorkerUnavailable
	}
	return nil
}

// A normal worker advances the journal head, so only startup requires the
// original pinned head to remain latest. Incident, key and mount changes must
// still stop new attempts after startup.
func (s *startupState) checkPin(cfg config) error {
	pin, err := mediaerasurejournal.ReadRestorePin(cfg.pinFile)
	if err != nil || pin != s.pin {
		return errWorkerUnavailable
	}
	mount, err := os.Stat(cfg.checkpointDir)
	if err != nil || !privateDirectory(mount) || !os.SameFile(mount, s.checkpointMount) {
		return errWorkerUnavailable
	}
	keys, err := loadSecrets(cfg)
	if err != nil {
		return errWorkerUnavailable
	}
	defer keys.clear()
	for _, pair := range [][2][]byte{{keys.journal, s.keys.journal}, {keys.verifier, s.keys.verifier}, {keys.request, s.keys.request}, {keys.seal, s.keys.seal}, {keys.dsn, s.keys.dsn}} {
		if !bytes.Equal(pair[0], pair[1]) {
			return errWorkerUnavailable
		}
	}
	return checkSocket(cfg.socket)
}

func (s *startupState) confirmStartup(ctx context.Context, cfg config) error {
	if err := s.checkPin(cfg); err != nil {
		return err
	}
	plan, err := media.LoadBoundPhotoRestorePlan(ctx, s.pin, s.journal, s.store, s.keys.verifier, cfg.maxFiles)
	if err != nil || plan.Checkpoint() != s.checkpoint {
		return errWorkerUnavailable
	}
	return s.checkPin(cfg)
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

func openPurger(ctx context.Context, state *startupState, seal []byte) (media.BoundPhotoVersionPurger, error) {
	client := &http.Client{Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	base, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(state.namespace.Region), awsconfig.WithHTTPClient(client))
	if err != nil {
		return nil, errWorkerUnavailable
	}
	purger, err := media.NewS3DeliveryPhotoPurger(ctx, base, state.namespace, seal, state.journal, state.client, state.pin.JournalSHA256, time.Now)
	if err != nil {
		return nil, errWorkerUnavailable
	}
	return purger, nil
}
