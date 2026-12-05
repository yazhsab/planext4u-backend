//go:build linux || darwin

package main

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

const envPrefix = "MEDIA_ERASURE_CHECKPOINT_"

type config struct {
	journalDir, storeDir, journalID, descriptor string
	journalKeyFile, requestKeyFile, seedFile    string
	socket                                      string
	socketMode                                  os.FileMode
	maxFiles                                    int
	cohort                                      mediaerasurejournal.Cohort
}

type secrets struct {
	journal, request []byte
	signer           ed25519.PrivateKey
}

func (s secrets) clear() {
	clear(s.journal)
	clear(s.request)
	clear(s.signer)
}

func loadConfig(getenv func(string) string, serving bool) (config, error) {
	value := func(key string) string { return getenv(envPrefix + key) }
	c := config{
		journalDir: value("JOURNAL_DIR"), storeDir: value("STORE_DIR"),
		journalID: value("JOURNAL_ID"), descriptor: value("JOURNAL_DESCRIPTOR_SHA256"),
		journalKeyFile: value("JOURNAL_KEY_FILE"), requestKeyFile: value("REQUEST_KEY_FILE"),
		seedFile: value("SIGNING_SEED_FILE"), maxFiles: mediaerasurejournal.MaxInventoryFiles,
	}
	switch raw := value("JOURNAL_COHORT"); raw {
	case "", string(mediaerasurejournal.CohortUnusedDeliverySignature):
		c.cohort = mediaerasurejournal.CohortUnusedDeliverySignature
	case string(mediaerasurejournal.CohortUnusedDeliveryPhoto):
		c.cohort = mediaerasurejournal.CohortUnusedDeliveryPhoto
	default:
		return config{}, mediaerasurejournal.ErrInvalid
	}
	id, err := uuid.Parse(c.journalID)
	if err != nil || id == uuid.Nil || id.String() != c.journalID || !validDescriptor(c.descriptor) {
		return config{}, mediaerasurejournal.ErrInvalid
	}
	if raw := value("MAX_FILES"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || strconv.Itoa(n) != raw || n < 1 || n > mediaerasurejournal.MaxInventoryFiles {
			return config{}, mediaerasurejournal.ErrInvalid
		}
		c.maxFiles = n
	}
	journal, journalInfo, err := privateDirectory(c.journalDir)
	if err != nil {
		return config{}, err
	}
	store, storeInfo, err := privateDirectory(c.storeDir)
	if err != nil {
		return config{}, err
	}
	if os.SameFile(journalInfo, storeInfo) || containsPath(journal, store) || containsPath(store, journal) {
		return config{}, mediaerasurejournal.ErrInvalid
	}
	for _, path := range []string{c.journalKeyFile, c.requestKeyFile, c.seedFile} {
		resolved, err := resolvePath(path)
		if err != nil || containsPath(journal, resolved) || containsPath(store, resolved) {
			return config{}, mediaerasurejournal.ErrInvalid
		}
	}
	if serving {
		c.socket = value("SOCKET")
		switch value("SOCKET_MODE") {
		case "", "0600":
			c.socketMode = 0o600
		case "0660":
			c.socketMode = 0o660
		default:
			return config{}, mediaerasurejournal.ErrInvalid
		}
		if !cleanAbsolutePath(c.socket) {
			return config{}, mediaerasurejournal.ErrInvalid
		}
		parent, err := resolvePath(filepath.Dir(c.socket))
		if err != nil || containsPath(journal, parent) || containsPath(store, parent) {
			return config{}, mediaerasurejournal.ErrInvalid
		}
	}
	return c, nil
}

func validDescriptor(value string) bool {
	if len(value) != 64 || value == strings.Repeat("0", 64) {
		return false
	}
	decoded, err := hex.DecodeString(value)
	return err == nil && hex.EncodeToString(decoded) == value
}

func cleanAbsolutePath(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path
}

func resolvePath(path string) (string, error) {
	if !cleanAbsolutePath(path) {
		return "", mediaerasurejournal.ErrInvalid
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", mediaerasurejournal.ErrUnavailable
	}
	return resolved, nil
}

func privateDirectory(path string) (string, os.FileInfo, error) {
	if !cleanAbsolutePath(path) {
		return "", nil, mediaerasurejournal.ErrInvalid
	}
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		return "", nil, mediaerasurejournal.ErrUnavailable
	}
	resolved, err := resolvePath(path)
	return resolved, info, err
}

func containsPath(parent, path string) bool {
	relative, err := filepath.Rel(parent, path)
	return err != nil || (relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)))
}

func requireEmpty(path string) error {
	directory, err := os.Open(path)
	if err != nil {
		return mediaerasurejournal.ErrUnavailable
	}
	defer directory.Close()
	names, err := directory.Readdirnames(1)
	if err != io.EOF || len(names) != 0 {
		return mediaerasurejournal.ErrConflict
	}
	return nil
}

func loadSecrets(config config) (secrets, error) {
	keys := make([][]byte, 0, 3)
	inodes := make([]os.FileInfo, 0, 3)
	defer func() {
		for _, key := range keys {
			clear(key)
		}
	}()
	for _, path := range []string{config.journalKeyFile, config.requestKeyFile, config.seedFile} {
		value, info, err := readKey(path)
		if err != nil {
			return secrets{}, err
		}
		for i, prior := range keys {
			if os.SameFile(inodes[i], info) || bytes.Equal(prior, value) {
				clear(value)
				return secrets{}, mediaerasurejournal.ErrInvalid
			}
		}
		keys = append(keys, value)
		inodes = append(inodes, info)
	}
	return secrets{journal: bytes.Clone(keys[0]), request: bytes.Clone(keys[1]), signer: ed25519.NewKeyFromSeed(keys[2])}, nil
}

func readKey(path string) ([]byte, os.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil || !privateKey(info) {
		return nil, nil, mediaerasurejournal.ErrUnavailable
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, nil, mediaerasurejournal.ErrUnavailable
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !privateKey(opened) || !os.SameFile(info, opened) {
		return nil, nil, mediaerasurejournal.ErrUnavailable
	}
	data, err := io.ReadAll(io.LimitReader(file, ed25519.SeedSize+1))
	if err != nil || len(data) != ed25519.SeedSize || bytes.Equal(data, make([]byte, ed25519.SeedSize)) {
		clear(data)
		return nil, nil, mediaerasurejournal.ErrInvalid
	}
	return data, opened, nil
}

func privateKey(info os.FileInfo) bool {
	return info != nil && info.Mode().IsRegular() && info.Size() == ed25519.SeedSize &&
		(info.Mode().Perm() == 0o400 || info.Mode().Perm() == 0o600)
}
