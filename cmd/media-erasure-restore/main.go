//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

const prefix = "MEDIA_ERASURE_RESTORE_"

type restoreConfig struct {
	pinFile, journalDir, storeDir string
	journalKeyFile, verifierFile  string
	databaseURLFile, databaseName string
	maxFiles                      int
}

func main() {
	syscall.Umask(0o077)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Getenv, os.Stdout, os.Stderr, nil)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, getenv func(string) string, output, diagnostics io.Writer, provider providerVerifier) int {
	if len(args) == 1 {
		switch args[0] {
		case "reconcile-terminal-photo-erasure", "adopt-terminal-photo-erasure", "replay-terminal-photo-erasure",
			"reconcile-legacy-terminal-photo-erasure", "adopt-legacy-terminal-photo-erasure", "replay-legacy-terminal-photo-erasure":
			value := func(name string) string { return getenv(photoRestorePrefix + name) }
			return runTerminalPhotoReconciliation(ctx, args[0], value, output, diagnostics)
		case "describe-legacy-terminal-photo", "inspect-legacy-terminal-photo", "plan-legacy-terminal-photo-erasure":
			value := func(name string) string { return getenv(photoRestorePrefix + name) }
			return runLegacyTerminalPhoto(ctx, args[0], value, output, diagnostics, loadPhotoAWSForRegion, time.Now)
		case "reserve-legacy-terminal-photo-erasure", "erase-legacy-terminal-photo", "verify-legacy-terminal-photo-erasure":
			value := func(name string) string { return getenv(photoRestorePrefix + name) }
			return runLegacyTerminalErasureOperation(ctx, args[0], value, output, diagnostics, loadPhotoAWSForRegion, time.Now)
		case "describe-terminal-photo", "inspect-terminal-photo", "plan-terminal-photo-erasure",
			"reserve-terminal-photo-erasure", "erase-terminal-photo", "verify-terminal-photo-erasure":
			value := func(name string) string { return getenv(photoRestorePrefix + name) }
			return runTerminalPhotoOperation(ctx, args[0], value, output, diagnostics,
				terminalPhotoDependencies{openReader: openTerminalPhotoReader, loadAWS: loadApprovedPhotoAWS, clock: time.Now})
		case "reconcile-photo-recovery", "adopt-photo-recovery":
			value := func(name string) string { return getenv(photoRestorePrefix + name) }
			return runStagedPhotoRecovery(ctx, args[0], value, output, diagnostics)
		case "prepare-photo-recovery", "describe-photo-recovery", "inspect-photo-recovery", "erase-photo-recovery", "erase-history-photo-recovery", "verify-photo-recovery":
			value := func(name string) string { return getenv(photoRestorePrefix + name) }
			return runApprovedPhotoRecovery(ctx, args[0], value, output, diagnostics, approvedPhotoProduction)
		case "preview-photo", "reconcile-photo", "recover-photo-pending":
			return runPhotoRestore(ctx, args[0], getenv, output, diagnostics, photoRestoreProduction)
		case "prepare-original", "describe-original", "erase-original", "verify-original":
			value := func(name string) string { return getenv(prefix + name) }
			return runOriginalRecovery(ctx, args[0], value, output, diagnostics)
		}
	}
	if len(args) != 1 || (args[0] != "preview" && args[0] != "reconcile" && args[0] != "observe-pending" && args[0] != "recover-pending" && args[0] != "adopt-recovery") {
		fmt.Fprintln(diagnostics, "usage: media-erasure-restore preview-photo|reconcile-photo|recover-photo-pending|prepare-photo-recovery|describe-photo-recovery|inspect-photo-recovery|erase-photo-recovery|erase-history-photo-recovery|verify-photo-recovery|reconcile-photo-recovery|adopt-photo-recovery|describe-legacy-terminal-photo|inspect-legacy-terminal-photo|plan-legacy-terminal-photo-erasure|reserve-legacy-terminal-photo-erasure|erase-legacy-terminal-photo|verify-legacy-terminal-photo-erasure|reconcile-legacy-terminal-photo-erasure|adopt-legacy-terminal-photo-erasure|replay-legacy-terminal-photo-erasure|describe-terminal-photo|inspect-terminal-photo|plan-terminal-photo-erasure|reserve-terminal-photo-erasure|erase-terminal-photo|verify-terminal-photo-erasure|reconcile-terminal-photo-erasure|adopt-terminal-photo-erasure|replay-terminal-photo-erasure|preview|reconcile|observe-pending|recover-pending|prepare-original|describe-original|erase-original|verify-original|adopt-recovery")
		return 2
	}
	value := func(name string) string { return getenv(prefix + name) }
	config, err := loadRestoreConfig(value, args[0] != "preview")
	if err != nil {
		fmt.Fprintln(diagnostics, "invalid media restore configuration")
		return 2
	}

	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	source, err := openPinnedSource(ctx, config)
	if err != nil {
		fmt.Fprintln(diagnostics, "independent journal checkpoint unavailable")
		return 1
	}
	defer source.close()
	if args[0] == "recover-pending" {
		return runRecoverPending(ctx, value, source, provider, output, diagnostics)
	}
	plan, err := source.plan(ctx)
	if err != nil {
		fmt.Fprintln(diagnostics, "independent journal checkpoint does not reconcile")
		return 1
	}
	if args[0] == "adopt-recovery" {
		return runAdoptRecovery(ctx, value, source, plan, output, diagnostics)
	}
	if args[0] == "preview" {
		if err := json.NewEncoder(output).Encode(plan.result(previewed)); err != nil {
			return 1
		}
		return 0
	}
	var entry restoreEntry
	if args[0] == "observe-pending" {
		sum := value("PENDING_RECEIPT_SHA256")
		if !validSHA(sum) {
			fmt.Fprintln(diagnostics, "an exact pending receipt digest is required")
			return 2
		}
		var found bool
		entry, found = plan.pendingEntry(sum)
		if !found {
			fmt.Fprintln(diagnostics, "pending receipt absent from the pinned scope")
			return 1
		}
	}
	if provider == nil {
		configured, err := configureRestoreProvider(value, config, plan.pin)
		if err != nil {
			fmt.Fprintln(diagnostics, "invalid read-only provider restore configuration")
			return 2
		}
		if configured != nil {
			defer configured.close()
			provider = configured
		}
	}
	owner, err := openScratchOwner(ctx, config)
	if err != nil {
		fmt.Fprintln(diagnostics, "restored owner database unavailable")
		return 1
	}
	defer owner.close()
	checkPin := func(ctx context.Context) error {
		current, err := source.plan(ctx)
		if err != nil || current.pin != plan.pin || current.inventory != plan.inventory ||
			!bytes.Equal(current.manifest, plan.manifest) {
			return errRestoreBlocked
		}
		return nil
	}
	if args[0] == "observe-pending" {
		observer, ok := provider.(pendingRestoreProvider)
		if !ok {
			fmt.Fprintln(diagnostics, "a separately configured read-only provider is required")
			return 2
		}
		guard := pgRecoveryGuard{owner: owner, pending: entry.status.Pending}
		result, err := observePending(ctx, plan, entry, observer, guard.WithRecoveryQuarantine, checkPin)
		if err != nil {
			fmt.Fprintln(diagnostics, "pending observation blocked; keep the serving gate closed")
			return 1
		}
		if json.NewEncoder(output).Encode(result) != nil {
			return 1
		}
		return 3
	}
	result, restoreErr := applyRestore(ctx, plan, owner, provider, checkPin)
	if err := json.NewEncoder(output).Encode(result); err != nil {
		return 1
	}
	if restoreErr != nil {
		fmt.Fprintln(diagnostics, "restore reconciliation blocked; keep the serving gate closed")
		return 1
	}
	if result.Status != released {
		return 3
	}
	return 0
}

func loadRestoreConfig(value func(string) string, reconcile bool) (restoreConfig, error) {
	config := restoreConfig{
		pinFile: value("PIN_FILE"), journalDir: value("JOURNAL_DIR"), storeDir: value("CHECKPOINT_DIR"),
		journalKeyFile: value("JOURNAL_KEY_FILE"), verifierFile: value("CHECKPOINT_PUBLIC_KEY_FILE"),
		maxFiles: mediaerasurejournal.MaxInventoryFiles,
	}
	if raw := value("MAX_FILES"); raw != "" {
		limit, err := strconv.Atoi(raw)
		if err != nil || strconv.Itoa(limit) != raw || limit < 1 || limit > mediaerasurejournal.MaxInventoryFiles {
			return restoreConfig{}, errRestoreBlocked
		}
		config.maxFiles = limit
	}
	if reconcile {
		config.databaseURLFile = value("DATABASE_URL_FILE")
		config.databaseName = value("DATABASE_NAME")
		if !scratchDatabaseName(config.databaseName) || !absolutePath(config.databaseURLFile) {
			return restoreConfig{}, errRestoreBlocked
		}
	}
	for _, path := range []string{config.pinFile, config.journalDir, config.storeDir, config.journalKeyFile, config.verifierFile} {
		if !absolutePath(path) {
			return restoreConfig{}, errRestoreBlocked
		}
	}
	if err := validateIndependentPaths(config); err != nil {
		return restoreConfig{}, err
	}
	return config, nil
}

func validateIndependentPaths(c restoreConfig) error {
	journalPath, err := filepath.EvalSymlinks(c.journalDir)
	if err != nil {
		return errRestoreBlocked
	}
	checkpointPath, err := filepath.EvalSymlinks(c.storeDir)
	if err != nil || withinPath(journalPath, checkpointPath) || withinPath(checkpointPath, journalPath) {
		return errRestoreBlocked
	}
	for _, path := range []string{c.pinFile, c.journalKeyFile, c.verifierFile} {
		physicalPath, err := filepath.EvalSymlinks(path)
		if err != nil || withinPath(journalPath, physicalPath) || withinPath(checkpointPath, physicalPath) {
			return errRestoreBlocked
		}
	}
	return nil
}

func absolutePath(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path
}

func withinPath(parent, candidate string) bool {
	rel, err := filepath.Rel(parent, candidate)
	return err != nil || rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

type pinnedSource struct {
	config   restoreConfig
	pin      restorePin
	journal  *mediaerasurejournal.Directory
	store    *mediaerasurejournal.CheckpointStore
	verifier ed25519.PublicKey
}

func openPinnedSource(ctx context.Context, config restoreConfig) (*pinnedSource, error) {
	pin, err := mediaerasurejournal.ReadRestorePin(config.pinFile)
	if err != nil {
		return nil, err
	}
	key, err := readPrivateFile(config.journalKeyFile, 32)
	if err != nil || len(key) != 32 {
		clear(key)
		return nil, errRestoreBlocked
	}
	defer clear(key)
	verifier, err := readPrivateFile(config.verifierFile, ed25519.PublicKeySize)
	if err != nil || len(verifier) != ed25519.PublicKeySize || checkpointSeedMatches(key, verifier) {
		return nil, errRestoreBlocked
	}
	journal, err := mediaerasurejournal.OpenDirectory(ctx, config.journalDir, pin.JournalID, key)
	if err != nil {
		return nil, errRestoreBlocked
	}
	store, err := mediaerasurejournal.OpenCheckpointStore(ctx, config.storeDir, pin.JournalID, pin.JournalSHA256, verifier)
	if err != nil {
		_ = journal.Close()
		return nil, errRestoreBlocked
	}
	return &pinnedSource{config: config, pin: pin, journal: journal, store: store, verifier: verifier}, nil
}

func (source *pinnedSource) close() {
	_ = source.store.Close()
	_ = source.journal.Close()
}

func (source *pinnedSource) plan(ctx context.Context) (restorePlan, error) {
	pin, err := mediaerasurejournal.ReadRestorePin(source.config.pinFile)
	if err != nil || pin != source.pin {
		return restorePlan{}, errRestoreBlocked
	}
	checkpoint, err := source.store.PinnedRestoreLatest(ctx, pin)
	if err != nil {
		return restorePlan{}, errRestoreBlocked
	}
	inventory, err := source.journal.Reconcile(ctx, source.config.maxFiles, checkpoint, pin.Checkpoint, source.verifier)
	if err != nil {
		return restorePlan{}, errRestoreBlocked
	}
	// Recheck the independent head and pin after the inventory read.
	_, err = source.store.PinnedRestoreLatest(ctx, pin)
	if err != nil {
		return restorePlan{}, errRestoreBlocked
	}
	confirmedPin, err := mediaerasurejournal.ReadRestorePin(source.config.pinFile)
	if err != nil || confirmedPin != pin {
		return restorePlan{}, errRestoreBlocked
	}
	return projectRestorePlan(pin, inventory)
}

func validSHA(value string) bool {
	if len(value) != 64 || value == strings.Repeat("0", 64) {
		return false
	}
	decoded, err := hex.DecodeString(value)
	return err == nil && hex.EncodeToString(decoded) == value
}

func readPrivateFile(path string, limit int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil || !privateFile(info, limit) {
		return nil, errRestoreBlocked
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, errRestoreBlocked
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !privateFile(opened, limit) || !os.SameFile(info, opened) {
		return nil, errRestoreBlocked
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || int64(len(data)) != info.Size() {
		return nil, errRestoreBlocked
	}
	return data, nil
}

func privateFile(info os.FileInfo, limit int64) bool {
	return info != nil && info.Mode().IsRegular() && info.Size() > 0 && info.Size() <= limit &&
		(info.Mode().Perm() == 0o400 || info.Mode().Perm() == 0o600)
}
