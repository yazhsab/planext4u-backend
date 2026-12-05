//go:build linux || darwin

package main

import (
	"bytes"
	"crypto/ed25519"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

const prefix = "MEDIA_BOUND_SIGNATURE_ERASURE_"

var errWorkerUnavailable = errors.New("bound signature erasure worker unavailable")

type config struct {
	enabled                                                                            bool
	pinFile, journalDir, checkpointDir, socket                                         string
	journalKeyFile, checkpointPublicKeyFile, requestKeyFile, sealFile, databaseURLFile string
	partition, accountID, region, bucket, uploadRole, workerRole                       string
	databaseLogin                                                                      string
	maxFiles                                                                           int
	interval, drain                                                                    time.Duration
}

func loadConfig(getenv func(string) string) (config, error) {
	value := func(key string) string { return getenv(prefix + key) }
	switch value("ENABLED") {
	case "", "false":
		return config{}, nil
	case "true":
	default:
		return config{}, errWorkerUnavailable
	}
	cfg := config{
		enabled: true, pinFile: value("PIN_FILE"), journalDir: value("JOURNAL_DIR"),
		checkpointDir: value("CHECKPOINT_DIR"), socket: value("CHECKPOINT_SOCKET"),
		journalKeyFile: value("JOURNAL_KEY_FILE"), checkpointPublicKeyFile: value("CHECKPOINT_PUBLIC_KEY_FILE"),
		requestKeyFile: value("CHECKPOINT_REQUEST_KEY_FILE"), sealFile: value("BARRIER_SEAL_FILE"),
		databaseURLFile: value("DATABASE_URL_FILE"), databaseLogin: value("DATABASE_LOGIN_ROLE"),
		partition: value("AWS_PARTITION"), accountID: value("AWS_ACCOUNT_ID"), region: value("AWS_REGION"),
		bucket: value("BUCKET"), uploadRole: value("UPLOAD_ROLE_ARN"), workerRole: value("WORKER_ROLE_ARN"),
	}
	maxFiles, err := readInt(value("MAX_FILES"), mediaerasurejournal.MaxInventoryFiles, 1, mediaerasurejournal.MaxInventoryFiles)
	if err != nil {
		return config{}, err
	}
	interval, err := readInt(value("INTERVAL_SECONDS"), 5, 1, 300)
	if err != nil {
		return config{}, err
	}
	drain, err := readInt(value("DRAIN_SECONDS"), 0, 1, 86400)
	if err != nil {
		return config{}, err
	}
	cfg.maxFiles = maxFiles
	cfg.interval, cfg.drain = time.Duration(interval)*time.Second, time.Duration(drain)*time.Second
	if !loginRole.MatchString(cfg.databaseLogin) || cfg.databaseLogin == workerGroup {
		return config{}, errWorkerUnavailable
	}
	if err := cfg.validatePaths(); err != nil {
		return config{}, err
	}
	return cfg, nil
}

func readInt(value string, fallback, min, max int) (int, error) {
	if value == "" {
		if fallback >= min {
			return fallback, nil
		}
		return 0, errWorkerUnavailable
	}
	n, err := strconv.Atoi(value)
	if err != nil || strconv.Itoa(n) != value || n < min || n > max {
		return 0, errWorkerUnavailable
	}
	return n, nil
}

func (cfg config) validatePaths() error {
	journal, journalInfo, err := resolve(cfg.journalDir)
	if err != nil || !privateDirectory(journalInfo) {
		return errWorkerUnavailable
	}
	checkpoint, checkpointInfo, err := resolve(cfg.checkpointDir)
	if err != nil || !privateDirectory(checkpointInfo) || os.SameFile(journalInfo, checkpointInfo) ||
		containsPath(journal, checkpoint) || containsPath(checkpoint, journal) {
		return errWorkerUnavailable
	}
	for _, path := range []string{cfg.pinFile, cfg.journalKeyFile, cfg.checkpointPublicKeyFile,
		cfg.requestKeyFile, cfg.sealFile, cfg.databaseURLFile, cfg.socket} {
		resolved, _, err := resolve(path)
		if err != nil || containsPath(journal, resolved) || containsPath(checkpoint, resolved) {
			return errWorkerUnavailable
		}
	}
	return checkSocket(cfg.socket)
}

func resolve(path string) (string, os.FileInfo, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return "", nil, errWorkerUnavailable
	}
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 {
		return "", nil, errWorkerUnavailable
	}
	physical, err := filepath.EvalSymlinks(path)
	return physical, info, err
}

func privateDirectory(info os.FileInfo) bool { return info.IsDir() && info.Mode().Perm() == 0o700 }

func containsPath(parent, candidate string) bool {
	relative, err := filepath.Rel(parent, candidate)
	return err != nil || relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func checkSocket(path string) error {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSocket == 0 || (info.Mode().Perm() != 0o600 && info.Mode().Perm() != 0o660) {
		return errWorkerUnavailable
	}
	return nil
}

type secrets struct {
	journal, request, seal, dsn []byte
	verifier                    ed25519.PublicKey
}

func (keys secrets) clear() {
	clear(keys.journal)
	clear(keys.request)
	clear(keys.seal)
	clear(keys.dsn)
}

func loadSecrets(cfg config) (secrets, error) {
	paths := []string{cfg.journalKeyFile, cfg.checkpointPublicKeyFile, cfg.requestKeyFile, cfg.sealFile, cfg.databaseURLFile}
	min := []int{32, ed25519.PublicKeySize, 32, 32, 1}
	max := []int{32, ed25519.PublicKeySize, 32, 64, 4096}
	keys := make([][]byte, 0, len(paths))
	files := make([]os.FileInfo, 0, len(paths))
	defer func() {
		for _, key := range keys {
			clear(key)
		}
	}()
	pinInfo, err := os.Lstat(cfg.pinFile)
	if err != nil {
		return secrets{}, errWorkerUnavailable
	}
	for i, path := range paths {
		key, info, err := readPrivate(path, min[i], max[i])
		if err != nil {
			return secrets{}, err
		}
		if os.SameFile(pinInfo, info) || bytes.Equal(key, make([]byte, len(key))) {
			clear(key)
			return secrets{}, errWorkerUnavailable
		}
		for j, prior := range keys {
			if os.SameFile(files[j], info) || bytes.Equal(prior, key) {
				clear(key)
				return secrets{}, errWorkerUnavailable
			}
		}
		keys = append(keys, key)
		files = append(files, info)
	}
	return secrets{
		journal: bytes.Clone(keys[0]), verifier: bytes.Clone(keys[1]), request: bytes.Clone(keys[2]),
		seal: bytes.Clone(keys[3]), dsn: bytes.Clone(keys[4]),
	}, nil
}

func readPrivate(path string, min, max int) ([]byte, os.FileInfo, error) {
	valid := func(info os.FileInfo) bool {
		return info.Mode().IsRegular() && (info.Mode().Perm() == 0o600 || info.Mode().Perm() == 0o400) &&
			info.Size() >= int64(min) && info.Size() <= int64(max)
	}
	info, err := os.Lstat(path)
	if err != nil || !valid(info) {
		return nil, nil, errWorkerUnavailable
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, nil, errWorkerUnavailable
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !valid(opened) || !os.SameFile(info, opened) {
		return nil, nil, errWorkerUnavailable
	}
	data, err := io.ReadAll(io.LimitReader(file, int64(max)+1))
	if err != nil || int64(len(data)) != info.Size() {
		clear(data)
		return nil, nil, errWorkerUnavailable
	}
	return data, opened, nil
}

var rolePath = regexp.MustCompile(`^[A-Za-z0-9_+=,.@/-]{1,512}$`)

func (cfg config) providerConfig(pin mediaerasurejournal.RestorePin) (media.S3SignatureOriginalConfig, error) {
	tenant, errTenant := uuid.Parse(pin.Scope.TenantID)
	namespace, errNamespace := uuid.Parse(pin.Scope.NamespaceID)
	if !pin.Valid() || errTenant != nil || errNamespace != nil || cfg.uploadRole == cfg.workerRole {
		return media.S3SignatureOriginalConfig{}, errWorkerUnavailable
	}
	binding := media.SignatureOriginalBinding{
		TenantID: tenant, GenerationID: namespace, Country: pin.Scope.Country,
		Partition: cfg.partition, AccountID: cfg.accountID, Region: cfg.region, Bucket: cfg.bucket,
		KeyPrefix: "tenants/" + tenant.String() + "/owners/",
	}
	fingerprint, err := binding.Fingerprint()
	if err != nil || fingerprint != pin.Scope.NamespaceSHA256 {
		return media.S3SignatureOriginalConfig{}, errWorkerUnavailable
	}
	prefix := "arn:" + binding.Partition + ":iam::" + binding.AccountID + ":role/"
	for _, role := range []string{cfg.uploadRole, cfg.workerRole} {
		path, matches := strings.CutPrefix(role, prefix)
		if !matches || !rolePath.MatchString(path) {
			return media.S3SignatureOriginalConfig{}, errWorkerUnavailable
		}
	}
	return media.S3SignatureOriginalConfig{Binding: binding, UploadRoleARN: cfg.uploadRole, WorkerRoleARN: cfg.workerRole}, nil
}
