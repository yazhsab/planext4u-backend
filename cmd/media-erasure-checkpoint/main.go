//go:build linux || darwin

package main

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

const usage = "usage: media-erasure-checkpoint provision|serve"

func main() {
	// Keep the socket private even between bind and the final explicit chmod.
	syscall.Umask(0o077)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Getenv, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, getenv func(string) string, output, diagnostic io.Writer) int {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h" || args[0] == "help") {
		fmt.Fprintln(output, usage)
		return 0
	}
	if len(args) != 1 || (args[0] != "provision" && args[0] != "serve") {
		fmt.Fprintln(diagnostic, usage)
		return 2
	}
	config, err := loadConfig(getenv, args[0] == "serve")
	if err != nil {
		fmt.Fprintln(diagnostic, "invalid checkpoint authority configuration")
		return 2
	}
	keys, err := loadSecrets(config)
	if err != nil {
		fmt.Fprintln(diagnostic, "checkpoint authority secret files unavailable or invalid")
		return 2
	}
	defer keys.clear()

	if args[0] == "provision" {
		provisionContext, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if err := provision(provisionContext, config, keys); err != nil {
			fmt.Fprintln(diagnostic, "checkpoint authority provisioning rejected")
			return 1
		}
		fmt.Fprintln(output, "checkpoint authority provisioned")
		return 0
	}
	if err := serve(ctx, config, keys, output); err != nil {
		fmt.Fprintln(diagnostic, "checkpoint authority could not serve or shut down safely")
		return 1
	}
	return 0
}

func provision(ctx context.Context, config config, keys secrets) error {
	journal, err := config.openJournal(ctx, keys.journal)
	if errors.Is(err, mediaerasurejournal.ErrUnavailable) {
		// A missing journal marker is an initial provisioning candidate
		// only while the independently mounted checkpoint root is empty.
		// Never stamp a fallback empty journal beside an existing head.
		if err := requireEmpty(config.storeDir); err != nil {
			return err
		}
		if err := config.provisionJournal(ctx, keys.journal); err != nil {
			return err
		}
		journal, err = config.openJournal(ctx, keys.journal)
	}
	if err != nil {
		return err
	}
	defer journal.Close()
	return mediaerasurejournal.ProvisionCheckpointStore(ctx, config.storeDir, config.descriptor, journal, config.maxFiles, keys.signer)
}

func openAuthority(ctx context.Context, config config, keys secrets) (*mediaerasurejournal.ProtectionAuthority, func(), error) {
	journal, err := config.openJournal(ctx, keys.journal)
	if err != nil {
		return nil, nil, err
	}
	store, err := mediaerasurejournal.OpenCheckpointStore(ctx, config.storeDir, config.journalID, config.descriptor, keys.signer.Public().(ed25519.PublicKey))
	if err != nil {
		_ = journal.Close()
		return nil, nil, err
	}
	closeAuthority := func() { _ = store.Close(); _ = journal.Close() }
	head, _, err := store.Latest(ctx)
	if err != nil {
		closeAuthority()
		return nil, nil, err
	}
	if (head.Checkpoint.Cohort == mediaerasurejournal.CohortUnusedDeliveryPhoto) != (config.cohort == mediaerasurejournal.CohortUnusedDeliveryPhoto) {
		closeAuthority()
		return nil, nil, mediaerasurejournal.ErrCheckpointMismatch
	}
	authority, err := mediaerasurejournal.NewProtectionAuthority(journal, store, config.maxFiles, keys.signer)
	if err != nil {
		closeAuthority()
		return nil, nil, err
	}
	return authority, closeAuthority, nil
}

func (c config) openJournal(ctx context.Context, key []byte) (*mediaerasurejournal.Directory, error) {
	if c.cohort == mediaerasurejournal.CohortUnusedDeliveryPhoto {
		return mediaerasurejournal.OpenDeliveryPhotoDirectory(ctx, c.journalDir, c.journalID, key)
	}
	return mediaerasurejournal.OpenDirectory(ctx, c.journalDir, c.journalID, key)
}

func (c config) provisionJournal(ctx context.Context, key []byte) error {
	if c.cohort == mediaerasurejournal.CohortUnusedDeliveryPhoto {
		return mediaerasurejournal.ProvisionDeliveryPhotoDirectory(ctx, c.journalDir, c.journalID, key)
	}
	return mediaerasurejournal.ProvisionDirectory(ctx, c.journalDir, c.journalID, key)
}
