//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

const fixtureJournalID = "45f236ce-470e-47ac-ac52-70ed9cb60058"

type fixture struct {
	env       map[string]string
	pin       mediaerasurejournal.RestorePin
	journal   *mediaerasurejournal.Directory
	inventory string
}

func setup(t *testing.T, signature ...bool) fixture {
	t.Helper()
	root := t.TempDir()
	journalDir, checkpointDir := filepath.Join(root, "journal"), filepath.Join(root, "checkpoint")
	for _, path := range []string{journalDir, checkpointDir} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	socketDir, err := os.MkdirTemp("/tmp", "p4u-bsw-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(socketDir) })
	socket := filepath.Join(socketDir, "s")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	if err := os.Chmod(socket, 0o600); err != nil {
		t.Fatal(err)
	}
	fixture := fixture{env: map[string]string{
		"ENABLED": "true", "PIN_FILE": filepath.Join(root, "pin"), "JOURNAL_DIR": journalDir,
		"CHECKPOINT_DIR": checkpointDir, "CHECKPOINT_SOCKET": socket, "MAX_FILES": "64",
		"JOURNAL_KEY_FILE": filepath.Join(root, "key"), "CHECKPOINT_PUBLIC_KEY_FILE": filepath.Join(root, "public"),
		"CHECKPOINT_REQUEST_KEY_FILE": filepath.Join(root, "request"), "BARRIER_SEAL_FILE": filepath.Join(root, "seal"),
		"DATABASE_URL_FILE": filepath.Join(root, "dsn"), "DATABASE_LOGIN_ROLE": "fixture_worker",
		"AWS_PARTITION": "aws", "AWS_ACCOUNT_ID": "123456789012", "AWS_REGION": "ap-south-1", "ORIGINAL_BUCKET": "p4u-photo-original-fixture", "PROCESSED_BUCKET": "p4u-photo-processed-fixture",
		"UPLOAD_ROLE_ARN":    "arn:aws:iam::123456789012:role/fixture-upload",
		"ERASURE_ROLE_ARN":   "arn:aws:iam::123456789012:role/fixture-worker",
		"PROCESSOR_ROLE_ARN": "arn:aws:iam::123456789012:role/fixture-processor",
		"DRAIN_SECONDS":      "15", "INTERVAL_SECONDS": "2",
	}}
	key := bytes.Repeat([]byte{3}, 32)
	signer := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{6}, 32))
	verifier := signer.Public().(ed25519.PublicKey)
	for name, contents := range map[string][]byte{
		"JOURNAL_KEY_FILE": key, "CHECKPOINT_PUBLIC_KEY_FILE": verifier, "CHECKPOINT_REQUEST_KEY_FILE": bytes.Repeat([]byte{5}, 32),
		"BARRIER_SEAL_FILE": bytes.Repeat([]byte{7}, 32),
		"DATABASE_URL_FILE": []byte("postgresql://fixture_worker@127.0.0.1:65534/scratch?sslmode=disable"),
	} {
		if err := os.WriteFile(fixture.env[name], contents, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	provision, open := mediaerasurejournal.ProvisionDeliveryPhotoDirectory, mediaerasurejournal.OpenDeliveryPhotoDirectory
	if len(signature) > 0 && signature[0] {
		provision, open = mediaerasurejournal.ProvisionDirectory, mediaerasurejournal.OpenDirectory
	}
	if err := provision(ctx, journalDir, fixtureJournalID, key); err != nil {
		t.Fatal(err)
	}
	fixture.journal, err = open(ctx, journalDir, fixtureJournalID, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fixture.journal.Close() })
	descriptor := strings.Repeat("d", 64)
	if err := mediaerasurejournal.ProvisionCheckpointStore(ctx, checkpointDir, descriptor, fixture.journal, 64, signer); err != nil {
		t.Fatal(err)
	}
	store, err := mediaerasurejournal.OpenCheckpointStore(ctx, checkpointDir, fixtureJournalID, descriptor, verifier)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	head, ref, err := store.Latest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	fixture.inventory = head.Checkpoint.InventorySHA256
	tenant := uuid.MustParse("26507830-d34f-4a0c-91f3-2ccbd25c377d")
	namespace := uuid.MustParse("e7ae58d9-cb5d-4397-95f4-a53d922ae62e")
	binding := media.DeliveryPhotoStorageBinding{
		TenantID: tenant, GenerationID: namespace, Country: "IN",
		Partition: fixture.env["AWS_PARTITION"], AccountID: fixture.env["AWS_ACCOUNT_ID"],
		Region: fixture.env["AWS_REGION"], OriginalBucket: fixture.env["ORIGINAL_BUCKET"], ProcessedBucket: fixture.env["PROCESSED_BUCKET"],
		UploadRoleARN: fixture.env["UPLOAD_ROLE_ARN"], ProcessorRoleARN: fixture.env["PROCESSOR_ROLE_ARN"], ErasureRoleARN: fixture.env["ERASURE_ROLE_ARN"],
		KeyPrefix: "tenants/" + tenant.String() + "/owners/",
	}
	bindingSHA, err := binding.Fingerprint()
	if err != nil {
		t.Fatal(err)
	}
	fixture.pin = mediaerasurejournal.RestorePin{
		RestoreID: "99f236ce-470e-47ac-ac52-70ed9cb60058", JournalID: fixtureJournalID, JournalSHA256: descriptor,
		Scope:      mediaerasurejournal.RestoreScope{TenantID: tenant.String(), Country: "IN", NamespaceID: namespace.String(), NamespaceSHA256: bindingSHA},
		Checkpoint: ref,
	}
	fixture.writePin(t, fixture.pin)
	return fixture
}

func (f fixture) writePin(t *testing.T, pin mediaerasurejournal.RestorePin) {
	t.Helper()
	data, err := json.Marshal(pin)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.env["PIN_FILE"], data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f fixture) getenv(name string) string { return f.env[strings.TrimPrefix(name, prefix)] }

func command(t *testing.T, f fixture, args []string, deps startupDependencies) (int, string) {
	t.Helper()
	var output, diagnostics bytes.Buffer
	code := run(t.Context(), args, f.getenv, &output, &diagnostics, deps)
	message := output.String() + diagnostics.String()
	for _, private := range []string{f.env["PIN_FILE"], f.env["DATABASE_LOGIN_ROLE"], f.pin.Scope.TenantID,
		f.pin.Scope.NamespaceID, f.pin.Checkpoint.SHA256, f.env["CHECKPOINT_SOCKET"]} {
		if private != "" && strings.Contains(message, private) {
			t.Fatal("command leaked a private configuration value")
		}
	}
	return code, message
}

func TestDisabledWorkerSkipsMountsAndDependencies(t *testing.T) {
	f := fixture{env: map[string]string{"ENABLED": "false", "DRAIN_SECONDS": "invalid", "PIN_FILE": "/no/such/file"}}
	for _, mode := range []string{"check", "run"} {
		code, output := command(t, f, []string{mode}, startupDependencies{})
		if code != 0 || output != "bound photo erasure worker disabled\n" {
			t.Fatal("disabled worker attempted setup")
		}
	}
	delete(f.env, "ENABLED")
	if code, _ := command(t, f, []string{"run"}, startupDependencies{}); code != 0 {
		t.Fatal("default enabled the worker")
	}
	f.env["ENABLED"] = "TRUE"
	if code, _ := command(t, f, []string{"run"}, startupDependencies{}); code != 2 {
		t.Fatal("noncanonical activation flag accepted")
	}
}

func TestCheckAndRunVerifyExactLocalGatesBeforeAWS(t *testing.T) {
	f := setup(t)
	var trace []string
	deps := startupDependencies{
		openDB: func(context.Context, config, []byte) (*pgxpool.Pool, error) {
			trace = append(trace, "db")
			return nil, nil
		},
		checkOwner: func(_ context.Context, _ *pgxpool.Pool, state *startupState) error {
			trace = append(trace, "owner")
			c := state.checkpoint
			if c.Ref != f.pin.Checkpoint || c.RestoreID.String() != f.pin.RestoreID || c.JournalID.String() != fixtureJournalID ||
				c.InventorySHA256 != f.inventory || c.DescriptorSHA256 != f.pin.Scope.NamespaceSHA256 ||
				c.NamespaceID.String() != f.pin.Scope.NamespaceID || c.JournalDescriptorSHA256 != f.pin.JournalSHA256 {
				t.Fatal("owner gate lost exact independently pinned scope")
			}
			return nil
		},
		openPurger: func(context.Context, *startupState, []byte) (media.BoundPhotoVersionPurger, error) {
			trace = append(trace, "aws")
			return nil, errWorkerUnavailable
		},
	}
	if code, _ := command(t, f, []string{"check"}, deps); code != 0 || !reflect.DeepEqual(trace, []string{"db", "owner"}) {
		t.Fatalf("read-only check bypassed gates or called AWS: %v", trace)
	}
	trace = nil
	if code, _ := command(t, f, []string{"run"}, deps); code != 1 || !reflect.DeepEqual(trace, []string{"db", "owner", "aws"}) {
		t.Fatalf("run performed AWS initialization before exact owner release: %v", trace)
	}
	trace = nil
	reject := deps
	reject.checkOwner = func(context.Context, *pgxpool.Pool, *startupState) error {
		trace = append(trace, "denied")
		return errWorkerUnavailable
	}
	if code, _ := command(t, f, []string{"run"}, reject); code != 1 || !reflect.DeepEqual(trace, []string{"db", "denied"}) {
		t.Fatalf("unreleased owner incident reached AWS: %v", trace)
	}
	trace = nil
	changed := deps
	changed.openPurger = func(context.Context, *startupState, []byte) (media.BoundPhotoVersionPurger, error) {
		trace = append(trace, "aws")
		newIncident := f.pin
		newIncident.RestoreID = "88f236ce-470e-47ac-ac52-70ed9cb60058"
		f.writePin(t, newIncident)
		return nil, nil
	}
	if code, _ := command(t, f, []string{"run"}, changed); code != 1 || !reflect.DeepEqual(trace, []string{"db", "owner", "aws"}) {
		t.Fatalf("changed incident reached worker after AWS preflight: %v", trace)
	}
}

func TestStartupRejectsStalePinTailScopeAndReusedCredentials(t *testing.T) {
	for label, mutate := range map[string]func(*testing.T, fixture){
		"stale pin": func(t *testing.T, f fixture) {
			pin := f.pin
			pin.Checkpoint.Generation++
			f.writePin(t, pin)
		},
		"wrong provider namespace": func(_ *testing.T, f fixture) { f.env["ORIGINAL_BUCKET"] = "p4u-other-fixture" },
		"wrong worker role account": func(_ *testing.T, f fixture) {
			f.env["ERASURE_ROLE_ARN"] = "arn:aws:iam::123456789013:role/other"
		},
		"same request and journal key": func(_ *testing.T, f fixture) { f.env["CHECKPOINT_REQUEST_KEY_FILE"] = f.env["JOURNAL_KEY_FILE"] },
		"unprotected tail": func(t *testing.T, f fixture) {
			now := time.Date(2026, 3, 12, 10, 30, 0, 0, time.UTC)
			change := "change-" + strings.Repeat("a", 64)
			_, err := f.journal.AppendPending(t.Context(), mediaerasurejournal.Pending{
				Anchor: mediaerasurejournal.Anchor{
					Scope: mediaerasurejournal.Scope{
						TenantID: f.pin.Scope.TenantID, Country: f.pin.Scope.Country,
						SubjectID: "e73b8e84-429c-41e2-9ffd-4d71e6ddd93c", AssetID: "b8fe5c26-0137-407c-a9b5-dfe13142389f",
						NamespaceID: f.pin.Scope.NamespaceID,
					},
					Cohort: mediaerasurejournal.CohortUnusedDeliveryPhoto, ResourceID: "cc067921-04ca-4918-a7ac-5e74d62d98cf",
					OriginalChangeID: change, RetainedRevision: 3, TombstoneRevision: 4, NamespaceSHA256: f.pin.Scope.NamespaceSHA256,
					ProviderVersionID: "synthetic-version", ProviderSHA256: strings.Repeat("c", 64),
					PhotoBundle:    mediaerasurejournal.PhotoBundleAnchor{OrderID: "09ae4168-2e4e-4c00-a148-6017c16a757c", CustomerID: "08ae4168-2e4e-4c00-a148-6017c16a757c", UsedPhotoID: "07ae4168-2e4e-4c00-a148-6017c16a757c", ProcessingVersion: media.PrivateProcessingVersion, DerivedVersionID: "derived-version", DerivedSHA256: strings.Repeat("b", 64)},
					LastRetainedAt: now.Add(-48 * time.Hour), UploadExpiresAt: now.Add(-72 * time.Hour),
				},
				ApprovalChangeID: change, PolicyRevision: 1, EvidenceID: "47ae4168-2e4e-4c00-a148-6017c16a757c",
				CatalogSHA256: strings.Repeat("d", 64), AuthorizedAt: now, CutoffAt: now.Add(-24 * time.Hour),
			})
			if err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(label, func(t *testing.T) {
			f := setup(t)
			mutate(t, f)
			if code, _ := command(t, f, []string{"run"}, startupDependencies{}); code == 0 {
				t.Fatal("invalid prerequisite reached worker startup")
			}
		})
	}
}

func TestRoleOnlyURLAndStrictWorkerRuntime(t *testing.T) {
	valid := "postgresql://fixture_worker@127.0.0.1:5432/scratch?sslmode=disable"
	if _, err := databaseConfig([]byte(valid), "fixture_worker"); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{
		"postgresql://planext4u_media_runtime@127.0.0.1/scratch", "postgresql://127.0.0.1/scratch",
		"postgresql://fixture_worker@127.0.0.1/scratch?role=planext4u_media_owner",
		"host=127.0.0.1 user=fixture_worker dbname=scratch",
	} {
		if _, err := databaseConfig([]byte(invalid), "fixture_worker"); !errors.Is(err, errWorkerUnavailable) {
			t.Fatal("shared or role-overridden DSN was accepted")
		}
	}
}

type jobFunc func(context.Context) (bool, error)

func (job jobFunc) RunOnce(ctx context.Context) (bool, error) { return job(ctx) }

func TestLoopFinishesBoundedActiveAttemptAndStopsOnNewIncident(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started, finish, result := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		result <- runLoop(ctx, time.Millisecond, jobFunc(func(active context.Context) (bool, error) {
			close(started)
			<-finish
			if active.Err() != nil {
				return false, errors.New("active attempt was interrupted")
			}
			deadline, bounded := active.Deadline()
			if !bounded || time.Until(deadline) > 25*time.Second {
				return false, errors.New("active attempt was unbounded")
			}
			return true, nil
		}), func(context.Context) error { return nil }, io.Discard)
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("worker did not begin first synthetic attempt")
	}
	cancel()
	close(finish)
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("worker did not stop after active attempt")
	}
	if err := runLoop(t.Context(), time.Second, jobFunc(func(context.Context) (bool, error) {
		t.Fatal("new quarantine allowed another claim")
		return false, nil
	}), func(context.Context) error { return errWorkerUnavailable }, io.Discard); !errors.Is(err, errWorkerUnavailable) {
		t.Fatal("new incident did not stop worker")
	}
}

func TestPhotoWorkerRejectsEmptySignatureHistory(t *testing.T) {
	f := setup(t, true)
	if code, _ := command(t, f, []string{"check"}, startupDependencies{}); code != 1 {
		t.Fatal("signature journal admitted as empty photo history")
	}
}

func TestPhotoWorkerActiveAuthorityChangeStopsNewAttempts(t *testing.T) {
	for _, which := range []string{"key", "directory", "incident"} {
		t.Run(which, func(t *testing.T) {
			f := setup(t)
			cfg, err := loadConfig(f.getenv)
			if err != nil {
				t.Fatal(err)
			}
			keys, err := loadSecrets(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer keys.clear()
			state, err := openStartupState(t.Context(), cfg, keys)
			if err != nil {
				t.Fatal(err)
			}
			defer state.close()
			if state.checkPin(cfg) != nil {
				t.Fatal("unchanged admission rejected")
			}
			switch which {
			case "key":
				if err := os.WriteFile(cfg.checkpointPublicKeyFile, bytes.Repeat([]byte{8}, 32), 0o600); err != nil {
					t.Fatal(err)
				}
			case "directory":
				if err := os.Chmod(cfg.checkpointDir, 0o750); err != nil {
					t.Fatal(err)
				}
				defer os.Chmod(cfg.checkpointDir, 0o700)
			case "incident":
				pin := f.pin
				pin.RestoreID = uuid.NewString()
				f.writePin(t, pin)
			}
			if state.checkPin(cfg) == nil {
				t.Fatal("rotated active authority admitted another attempt")
			}
		})
	}
}
