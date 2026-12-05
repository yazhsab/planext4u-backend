//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

const photoRestorePrefix = "MEDIA_PHOTO_RESTORE_"

var photoSQLName = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

type photoRestoreDependencies struct {
	openDatabase func(context.Context, restoreConfig, string) (*pgxpool.Pool, error)
	openProvider func(context.Context, media.DeliveryPhotoStorageBinding, string, []byte) (media.BoundPhotoRestoreVerifier, error)
}

var photoRestoreProduction = photoRestoreDependencies{openDatabase: openPhotoRestoreDatabase, openProvider: openPhotoRestoreProvider}

type photoPinnedSource struct {
	*pinnedSource
	checkpointMount  os.FileInfo
	journalKeySHA256 [sha256.Size]byte
}

func openPhotoPinnedSource(ctx context.Context, c restoreConfig) (*photoPinnedSource, error) {
	pin, err := mediaerasurejournal.ReadRestorePin(c.pinFile)
	if err != nil || pin.Scope.Country != "IN" {
		return nil, errRestoreBlocked
	}
	key, err := readPrivateFile(c.journalKeyFile, 32)
	if err != nil || len(key) != 32 {
		clear(key)
		return nil, errRestoreBlocked
	}
	defer clear(key)
	public, err := readPrivateFile(c.verifierFile, ed25519.PublicKeySize)
	if err != nil || len(public) != ed25519.PublicKeySize || bytes.Equal(key, public) || checkpointSeedMatches(key, public) {
		return nil, errRestoreBlocked
	}
	mount, err := os.Stat(c.storeDir)
	if err != nil || !mount.IsDir() || mount.Mode().Perm() != 0o700 {
		return nil, errRestoreBlocked
	}
	journal, err := mediaerasurejournal.OpenDeliveryPhotoDirectory(ctx, c.journalDir, pin.JournalID, key)
	if err != nil {
		return nil, errRestoreBlocked
	}
	store, err := mediaerasurejournal.OpenCheckpointStore(ctx, c.storeDir, pin.JournalID, pin.JournalSHA256, public)
	if err != nil {
		_ = journal.Close()
		return nil, errRestoreBlocked
	}
	return &photoPinnedSource{&pinnedSource{config: c, pin: pin, journal: journal, store: store, verifier: public}, mount, sha256.Sum256(key)}, nil
}

func (s *photoPinnedSource) plan(ctx context.Context) (media.BoundPhotoRestorePlan, error) {
	if err := s.check(ctx); err != nil {
		return media.BoundPhotoRestorePlan{}, err
	}
	plan, err := media.LoadBoundPhotoRestorePlan(ctx, s.pin, s.journal, s.store, s.verifier, s.config.maxFiles)
	if err != nil {
		return media.BoundPhotoRestorePlan{}, errRestoreBlocked
	}
	if err := s.check(ctx); err != nil {
		return media.BoundPhotoRestorePlan{}, err
	}
	if _, err := s.store.PinnedLatest(ctx, s.pin); err != nil {
		return media.BoundPhotoRestorePlan{}, errRestoreBlocked
	}
	return plan, nil
}
func (s *photoPinnedSource) check(ctx context.Context) error {
	pin, err := mediaerasurejournal.ReadRestorePin(s.config.pinFile)
	if err != nil || pin != s.pin || s.journal.CheckMount(ctx) != nil {
		return errRestoreBlocked
	}
	public, err := readPrivateFile(s.config.verifierFile, ed25519.PublicKeySize)
	if err != nil || !bytes.Equal(public, s.verifier) {
		return errRestoreBlocked
	}
	key, err := readPrivateFile(s.config.journalKeyFile, 32)
	defer clear(key)
	if err != nil || len(key) != 32 || sha256.Sum256(key) != s.journalKeySHA256 {
		return errRestoreBlocked
	}
	mount, err := os.Stat(s.config.storeDir)
	if err != nil || mount.Mode().Perm() != 0o700 || !os.SameFile(s.checkpointMount, mount) {
		return errRestoreBlocked
	}
	return nil
}

func runPhotoRestore(ctx context.Context, mode string, getenv func(string) string, output, diagnostic io.Writer, deps photoRestoreDependencies) int {
	value := func(name string) string { return getenv(photoRestorePrefix + name) }
	cfg, err := loadRestoreConfig(value, false)
	if err != nil {
		fmt.Fprintln(diagnostic, "invalid photo restore configuration")
		return 2
	}
	login := value("DATABASE_LOGIN_ROLE")
	if mode == "reconcile-photo" || mode == "recover-photo-pending" {
		cfg.databaseURLFile, cfg.databaseName = value("DATABASE_URL_FILE"), value("DATABASE_NAME")
		if !photoSQLName.MatchString(cfg.databaseName) || strings.HasPrefix(cfg.databaseName, "template") || cfg.databaseName == "postgres" ||
			!photoSQLName.MatchString(login) || login == "planext4u_media_owner" || !absolutePath(cfg.databaseURLFile) {
			fmt.Fprintln(diagnostic, "invalid photo restore database configuration")
			return 2
		}
		path, err := os.Stat(cfg.databaseURLFile)
		physical, _, resolveErr := resolvePhotoPath(cfg.databaseURLFile)
		journalPhysical, _, journalErr := resolvePhotoPath(cfg.journalDir)
		storePhysical, _, storeErr := resolvePhotoPath(cfg.storeDir)
		if err != nil || !privateFile(path, 4096) || resolveErr != nil || journalErr != nil || storeErr != nil || withinPath(journalPhysical, physical) || withinPath(storePhysical, physical) {
			fmt.Fprintln(diagnostic, "invalid photo restore database secret")
			return 2
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	source, err := openPhotoPinnedSource(ctx, cfg)
	if err != nil {
		fmt.Fprintln(diagnostic, "independent photo journal unavailable")
		return 1
	}
	defer source.close()
	if mode == "recover-photo-pending" {
		return runPhotoPendingRecovery(ctx, value, source, output, diagnostic, deps)
	}
	plan, err := source.plan(ctx)
	if err != nil {
		fmt.Fprintln(diagnostic, "independent photo checkpoint does not reconcile")
		return 1
	}
	if mode == "preview-photo" {
		result := plan.Summary()
		result.Status = "PREVIEW"
		if json.NewEncoder(output).Encode(result) != nil {
			return 1
		}
		return 0
	}
	var provider media.BoundPhotoRestoreVerifier
	var providerCleanup func()
	switch value("PROVIDER_ENABLED") {
	case "", "false":
	case "true":
		binding, role, seal, cleanup, err := photoRestoreProviderConfig(value, source.pin, cfg)
		if err != nil {
			fmt.Fprintln(diagnostic, "invalid read-only photo provider configuration")
			return 2
		}
		providerCleanup = cleanup
		provider = &lazyPhotoRestoreProvider{binding: binding, role: role, seal: seal, open: deps.openProvider}
	default:
		fmt.Fprintln(diagnostic, "invalid read-only photo provider flag")
		return 2
	}
	if providerCleanup != nil {
		defer providerCleanup()
	}
	pool, err := deps.openDatabase(ctx, cfg, login)
	if err != nil {
		fmt.Fprintln(diagnostic, "photo restore owner unavailable")
		return 1
	}
	defer pool.Close()
	restorer, err := media.NewBoundPhotoRestorer(pool, plan)
	if err != nil {
		fmt.Fprintln(diagnostic, "photo restore owner unavailable")
		return 1
	}
	checkpoint := plan.Checkpoint()
	checkPin := func(ctx context.Context) error {
		current, err := source.plan(ctx)
		if err != nil || current.Checkpoint() != checkpoint {
			return errRestoreBlocked
		}
		return nil
	}
	result, err := restorer.Reconcile(ctx, provider, checkPin)
	if err != nil {
		// A failed recheck cannot certify the owner's current quarantine or
		// revoke an earlier immutable release. Report the attempt as blocked.
		result.Status = "BLOCKED"
	}
	if json.NewEncoder(output).Encode(result) != nil {
		return 1
	}
	if err != nil {
		fmt.Fprintln(diagnostic, "photo restore blocked; owner release was not verified")
		return 1
	}
	if result.Status != "RELEASED" {
		return 3
	}
	return 0
}

type lazyPhotoRestoreProvider struct {
	binding  media.DeliveryPhotoStorageBinding
	role     string
	seal     []byte
	open     func(context.Context, media.DeliveryPhotoStorageBinding, string, []byte) (media.BoundPhotoRestoreVerifier, error)
	provider media.BoundPhotoRestoreVerifier
}

// Credential discovery, STS and read-only storage access occur only after
// Reconcile has committed the exact owner's durable quarantine.
func (p *lazyPhotoRestoreProvider) VerifyPhotoBundleRestore(ctx context.Context, s mediaerasurejournal.Status) (string, time.Time, error) {
	if p.provider == nil {
		provider, err := p.open(ctx, p.binding, p.role, p.seal)
		if err != nil || provider == nil {
			return "", time.Time{}, errRestoreBlocked
		}
		p.provider = provider
	}
	return p.provider.VerifyPhotoBundleRestore(ctx, s)
}

func (p *lazyPhotoRestoreProvider) VerifyPendingPhotoBundleRestore(ctx context.Context, pending mediaerasurejournal.PendingReceipt) (mediaerasurejournal.Verified, error) {
	if p.provider == nil {
		var err error
		p.provider, err = p.open(ctx, p.binding, p.role, p.seal)
		if err != nil {
			return mediaerasurejournal.Verified{}, err
		}
	}
	observer, ok := p.provider.(mediaerasurejournal.PhotoRecoveryProviderObserver)
	if !ok {
		return mediaerasurejournal.Verified{}, errRestoreBlocked
	}
	return observer.VerifyPendingPhotoBundleRestore(ctx, pending)
}

func resolvePhotoPath(path string) (string, os.FileInfo, error) {
	if !absolutePath(path) {
		return "", nil, errRestoreBlocked
	}
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 {
		return "", nil, errRestoreBlocked
	}
	physical, err := filepath.EvalSymlinks(path)
	return physical, info, err
}

func photoRestoreProviderConfig(value func(string) string, pin mediaerasurejournal.RestorePin, cfg restoreConfig) (media.DeliveryPhotoStorageBinding, string, []byte, func(), error) {
	b, role, err := photoRestoreProviderBinding(value, pin)
	if err != nil {
		return media.DeliveryPhotoStorageBinding{}, "", nil, nil, err
	}
	sealPath, _, err := resolvePhotoPath(value("BARRIER_SEAL_FILE"))
	journal, _, jErr := resolvePhotoPath(cfg.journalDir)
	store, _, sErr := resolvePhotoPath(cfg.storeDir)
	if err != nil || jErr != nil || sErr != nil || withinPath(journal, sealPath) || withinPath(store, sealPath) {
		return media.DeliveryPhotoStorageBinding{}, "", nil, nil, errRestoreBlocked
	}
	seal, err := readPrivateFile(value("BARRIER_SEAL_FILE"), 64)
	if err != nil || len(seal) < 32 || bytes.Equal(seal, make([]byte, len(seal))) {
		clear(seal)
		return media.DeliveryPhotoStorageBinding{}, "", nil, nil, errRestoreBlocked
	}
	for _, secret := range []string{cfg.journalKeyFile, cfg.verifierFile, cfg.pinFile, cfg.databaseURLFile} {
		data, readErr := readPrivateFile(secret, 4096)
		same := readErr == nil && bytes.Equal(data, seal)
		if secret == cfg.verifierFile && len(seal) == 32 && checkpointSeedMatches(seal, data) {
			same = true
		}
		clear(data)
		if readErr != nil || same {
			clear(seal)
			return media.DeliveryPhotoStorageBinding{}, "", nil, nil, errRestoreBlocked
		}
	}
	return b, role, seal, func() { clear(seal) }, nil
}

func photoRestoreProviderBinding(value func(string) string, pin mediaerasurejournal.RestorePin) (media.DeliveryPhotoStorageBinding, string, error) {
	if !pin.Valid() || pin.Scope.Country != "IN" {
		return media.DeliveryPhotoStorageBinding{}, "", errRestoreBlocked
	}
	tenant, namespace := uuid.MustParse(pin.Scope.TenantID), uuid.MustParse(pin.Scope.NamespaceID)
	b := media.DeliveryPhotoStorageBinding{TenantID: tenant, GenerationID: namespace, Country: pin.Scope.Country, Partition: value("AWS_PARTITION"), AccountID: value("AWS_ACCOUNT_ID"), Region: value("AWS_REGION"),
		OriginalBucket: value("ORIGINAL_BUCKET"), ProcessedBucket: value("PROCESSED_BUCKET"), KeyPrefix: "tenants/" + tenant.String() + "/owners/", UploadRoleARN: value("UPLOAD_ROLE_ARN"), ProcessorRoleARN: value("PROCESSOR_ROLE_ARN"), ErasureRoleARN: value("ERASURE_ROLE_ARN")}
	sum, err := b.Fingerprint()
	role := value("READ_ROLE_ARN")
	prefix := "arn:" + b.Partition + ":iam::" + b.AccountID + ":role/"
	path, match := strings.CutPrefix(role, prefix)
	if err != nil || sum != pin.Scope.NamespaceSHA256 || !match || !photoReaderRole.MatchString(path) || role == b.UploadRoleARN || role == b.ProcessorRoleARN || role == b.ErasureRoleARN {
		return media.DeliveryPhotoStorageBinding{}, "", errRestoreBlocked
	}
	return b, role, nil
}

var photoReaderRole = regexp.MustCompile(`^[A-Za-z0-9_+=,.@/-]{1,512}$`)

func openPhotoRestoreProvider(ctx context.Context, b media.DeliveryPhotoStorageBinding, role string, seal []byte) (media.BoundPhotoRestoreVerifier, error) {
	client := &http.Client{Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	base, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(b.Region), awsconfig.WithHTTPClient(client))
	if err != nil {
		return nil, errRestoreBlocked
	}
	return media.NewS3DeliveryPhotoRestoreVerifier(ctx, base, b, role, seal, time.Now)
}

func photoRestoreDatabaseConfig(dsn []byte, cfg restoreConfig, login string) (*pgxpool.Config, error) {
	uri, err := url.Parse(strings.TrimSpace(string(dsn)))
	if err != nil || (uri.Scheme != "postgres" && uri.Scheme != "postgresql") || uri.User == nil || uri.User.Username() != login || uri.Path != "/"+cfg.databaseName || !photoSQLName.MatchString(login) || login == "planext4u_media_owner" {
		return nil, errRestoreBlocked
	}
	settings, err := pgxpool.ParseConfig(uri.String())
	if err != nil || settings.ConnConfig.User != login || settings.ConnConfig.Database != cfg.databaseName {
		return nil, errRestoreBlocked
	}
	for _, parameter := range []string{"role", "session_authorization", "options"} {
		if _, exists := settings.ConnConfig.RuntimeParams[parameter]; exists {
			return nil, errRestoreBlocked
		}
	}
	settings.MaxConns, settings.MinConns, settings.MinIdleConns = 2, 0, 0
	settings.ConnConfig.ConnectTimeout = 5 * time.Second
	settings.ConnConfig.RuntimeParams["application_name"] = "media-photo-restore"
	settings.ConnConfig.RuntimeParams["search_path"] = "pg_catalog"
	settings.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		return initializePhotoRestoreOwner(ctx, c, login, cfg.databaseName)
	}
	return settings, nil
}

func openPhotoRestoreDatabase(ctx context.Context, cfg restoreConfig, login string) (*pgxpool.Pool, error) {
	dsn, err := readPrivateFile(cfg.databaseURLFile, 4096)
	if err != nil {
		return nil, errRestoreBlocked
	}
	defer clear(dsn)
	settings, err := photoRestoreDatabaseConfig(dsn, cfg, login)
	if err != nil {
		return nil, err
	}
	pool, err := pgxpool.NewWithConfig(ctx, settings)
	if err != nil {
		return nil, errRestoreBlocked
	}
	if pool.Ping(ctx) != nil {
		pool.Close()
		return nil, errRestoreBlocked
	}
	return pool, nil
}

func initializePhotoRestoreOwner(ctx context.Context, c *pgx.Conn, login, database string) error {
	var valid bool
	err := c.QueryRow(ctx, `SELECT current_database()=$2 AND session_user=$1::name AND current_user=$1::name
 AND EXISTS(SELECT 1 FROM pg_roles l JOIN pg_roles o ON o.rolname='planext4u_media_owner'
 WHERE l.rolname=$1 AND l.rolcanlogin AND NOT o.rolcanlogin
 AND NOT(l.rolinherit OR l.rolsuper OR l.rolcreaterole OR l.rolcreatedb OR l.rolreplication OR l.rolbypassrls
 OR o.rolsuper OR o.rolcreaterole OR o.rolcreatedb OR o.rolreplication OR o.rolbypassrls)
 AND EXISTS(SELECT 1 FROM pg_auth_members m WHERE m.member=l.oid AND m.roleid=o.oid AND m.set_option AND NOT m.inherit_option AND NOT m.admin_option)
 AND NOT EXISTS(SELECT 1 FROM pg_auth_members m WHERE m.member=l.oid AND (m.roleid<>o.oid OR m.inherit_option OR m.admin_option OR NOT m.set_option))
 AND NOT EXISTS(SELECT 1 FROM pg_auth_members m WHERE m.member=o.oid)
 AND NOT EXISTS(SELECT 1 FROM pg_database d WHERE d.datname=current_database() AND d.datdba=l.oid)
 AND NOT has_schema_privilege(l.oid,'media','CREATE')
 AND NOT EXISTS(SELECT 1 FROM pg_class t JOIN pg_namespace n ON n.oid=t.relnamespace WHERE n.nspname='media' AND t.relkind IN('r','p','v','m','f')
 AND (has_table_privilege(l.oid,t.oid,'SELECT,INSERT,UPDATE,DELETE,TRUNCATE,REFERENCES,TRIGGER')
 OR has_any_column_privilege(l.oid,t.oid,'SELECT,INSERT,UPDATE,REFERENCES')))
 AND NOT EXISTS(SELECT 1 FROM pg_proc p JOIN pg_namespace n ON n.oid=p.pronamespace WHERE n.nspname='media' AND p.prorettype<>'pg_catalog.trigger'::regtype AND has_function_privilege(l.oid,p.oid,'EXECUTE')))`, login, database).Scan(&valid)
	if err != nil || !valid {
		return errRestoreBlocked
	}
	if _, err := c.Exec(ctx, `SET ROLE planext4u_media_owner`); err != nil {
		return errRestoreBlocked
	}
	if err := c.QueryRow(ctx, `SELECT current_user='planext4u_media_owner' AND media.bound_delivery_photo_restore_guards_ready()`).Scan(&valid); err != nil || !valid {
		return errRestoreBlocked
	}
	return nil
}
