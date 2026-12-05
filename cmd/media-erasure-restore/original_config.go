//go:build linux || darwin

package main

import (
	"context"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const originalRecoveryRole = "planext4u_media_bound_restore_recovery_runtime"
const maxOriginalSourceGeneration = math.MaxInt64 - 1

var originalLoginFormat = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

type originalRecoveryConfig struct {
	source       restoreConfig
	asset, lease uuid.UUID
	login        string
	change       string
	inventory    string
	pendingHead  string
	successor    string
	drain        time.Duration
	scopeFile    string
	fenceFile    string
	fenceKeyFile string
}

func loadOriginalRecoveryConfig(phase string, value func(string) string) (originalRecoveryConfig, error) {
	source, err := loadRestoreConfig(value, true)
	if err != nil {
		return originalRecoveryConfig{}, err
	}
	asset, assetOK := originalRecoveryUUID(value("RECOVERY_ASSET_ID"))
	lease, leaseOK := originalRecoveryUUID(value("RECOVERY_LEASE_ID"))
	login, change := value("RECOVERY_DATABASE_LOGIN_ROLE"), value("RECOVERY_CHANGE_ID")
	inventory, rawDrain := value("RECOVERY_INVENTORY_SHA256"), value("RECOVERY_DRAIN_SECONDS")
	seconds, drainErr := strconv.Atoi(rawDrain)
	if !assetOK || !leaseOK || !originalLoginFormat.MatchString(login) || login == originalRecoveryRole ||
		!strings.HasPrefix(change, "change-") || !validSHA(strings.TrimPrefix(change, "change-")) || !validSHA(inventory) ||
		drainErr != nil || strconv.Itoa(seconds) != rawDrain || seconds < 1 || seconds > 86400 {
		return originalRecoveryConfig{}, errRestoreBlocked
	}
	config := originalRecoveryConfig{source: source, asset: asset, lease: lease, login: login, change: change, inventory: inventory,
		drain: time.Duration(seconds) * time.Second, pendingHead: value("RECOVERY_PENDING_CHECKPOINT_SHA256"),
		successor: value("RECOVERY_SUCCESSOR_RESTORE_ID"), scopeFile: value("PROVIDER_FENCE_SCOPE_FILE"),
		fenceFile: value("PROVIDER_FENCE_FILE"), fenceKeyFile: value("PROVIDER_FENCE_PUBLIC_KEY_FILE")}
	if phase != "prepare-original" && !validSHA(config.pendingHead) {
		return originalRecoveryConfig{}, errRestoreBlocked
	}
	inputs := []string{source.pinFile, source.journalKeyFile, source.verifierFile, source.databaseURLFile}
	if phase == "erase-original" || phase == "verify-original" {
		inputs = append(inputs, value("PROVIDER_BARRIER_SEAL_FILE"))
	}
	signerFile := value("RECOVERY_SIGNING_SEED_FILE")
	switch phase {
	case "prepare-original":
		inputs = append(inputs, signerFile)
	case "verify-original":
		if _, ok := originalRecoveryUUID(config.successor); !ok {
			return originalRecoveryConfig{}, errRestoreBlocked
		}
		inputs = append(inputs, signerFile)
	case "describe-original", "erase-original":
		if signerFile != "" {
			return originalRecoveryConfig{}, errRestoreBlocked
		}
		if phase == "describe-original" {
			if value("PROVIDER_BARRIER_SEAL_FILE") != "" || !originalRecoveryOutputPath(source, config.scopeFile) {
				return originalRecoveryConfig{}, errRestoreBlocked
			}
		} else {
			inputs = append(inputs, config.fenceFile, config.fenceKeyFile)
		}
	default:
		return originalRecoveryConfig{}, errRestoreBlocked
	}
	if err := checkOriginalRecoveryFiles(source, inputs); err != nil {
		return originalRecoveryConfig{}, err
	}
	return config, nil
}

func originalRecoveryUUID(value string) (uuid.UUID, bool) {
	id, err := uuid.Parse(value)
	return id, err == nil && id != uuid.Nil && id.String() == value
}

func checkOriginalRecoveryFiles(config restoreConfig, paths []string) error {
	seen := make([]os.FileInfo, 0, len(paths))
	for _, path := range paths {
		if !originalRecoveryOutputPath(config, path) {
			return errRestoreBlocked
		}
		info, err := os.Lstat(path)
		if err != nil || !privateFile(info, 16<<10) {
			return errRestoreBlocked
		}
		for _, prior := range seen {
			if os.SameFile(prior, info) {
				return errRestoreBlocked
			}
		}
		seen = append(seen, info)
	}
	return nil
}

func originalRecoveryOutputPath(config restoreConfig, path string) bool {
	if !absolutePath(path) {
		return false
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return false
	}
	for _, root := range []string{config.journalDir, config.storeDir} {
		physical, err := filepath.EvalSymlinks(root)
		if err != nil || withinPath(physical, filepath.Join(parent, filepath.Base(path))) {
			return false
		}
	}
	return true
}

func openOriginalRecoveryDatabase(ctx context.Context, config originalRecoveryConfig) (*pgxpool.Pool, error) {
	dsn, err := readPrivateFile(config.source.databaseURLFile, 4096)
	if err != nil {
		return nil, errRestoreBlocked
	}
	defer clear(dsn)
	settings, err := originalRecoveryDatabaseConfig(strings.TrimSpace(string(dsn)), config)
	if err != nil {
		return nil, err
	}
	pool, err := pgxpool.NewWithConfig(ctx, settings)
	if err != nil {
		return nil, errRestoreBlocked
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, errRestoreBlocked
	}
	return pool, nil
}

func originalRecoveryDatabaseConfig(dsn string, config originalRecoveryConfig) (*pgxpool.Config, error) {
	uri, err := url.Parse(dsn)
	if err != nil || (uri.Scheme != "postgresql" && uri.Scheme != "postgres") || uri.User == nil || uri.User.Username() != config.login ||
		uri.Path != "/"+config.source.databaseName || !scratchDatabaseName(config.source.databaseName) {
		return nil, errRestoreBlocked
	}
	query, err := url.ParseQuery(uri.RawQuery)
	if err != nil {
		return nil, errRestoreBlocked
	}
	for name, values := range query {
		switch name {
		case "host", "port", "sslmode":
			if len(values) != 1 || values[0] == "" {
				return nil, errRestoreBlocked
			}
		default:
			return nil, errRestoreBlocked
		}
	}
	settings, err := pgxpool.ParseConfig(dsn)
	if err != nil || settings.ConnConfig.User != config.login || settings.ConnConfig.Database != config.source.databaseName ||
		!scratchHost(settings.ConnConfig.Host) {
		return nil, errRestoreBlocked
	}
	for _, parameter := range []string{"role", "session_authorization", "options"} {
		if _, exists := settings.ConnConfig.RuntimeParams[parameter]; exists {
			return nil, errRestoreBlocked
		}
	}
	for _, fallback := range settings.ConnConfig.Fallbacks {
		if !scratchHost(fallback.Host) {
			return nil, errRestoreBlocked
		}
	}
	settings.ConnConfig.ConnectTimeout = 5 * time.Second
	settings.ConnConfig.RuntimeParams["search_path"] = "pg_catalog"
	settings.ConnConfig.RuntimeParams["application_name"] = "media-signature-restore-recovery"
	settings.MaxConns, settings.MinConns, settings.MinIdleConns = 1, 0, 0
	settings.AfterConnect = func(ctx context.Context, connection *pgx.Conn) error {
		var allowed bool
		if err := connection.QueryRow(ctx, `SELECT session_user::text=$1 AND current_user::text=$1 AND current_database()::text=$2`,
			config.login, config.source.databaseName).Scan(&allowed); err != nil || !allowed {
			return errRestoreBlocked
		}
		if _, err := connection.Exec(ctx, `SET ROLE planext4u_media_bound_restore_recovery_runtime`); err != nil {
			return errRestoreBlocked
		}
		if err := connection.QueryRow(ctx, `SELECT session_user::text=$1 AND current_user::text=$2`, config.login, originalRecoveryRole).Scan(&allowed); err != nil || !allowed {
			return errRestoreBlocked
		}
		return nil
	}
	return settings, nil
}
