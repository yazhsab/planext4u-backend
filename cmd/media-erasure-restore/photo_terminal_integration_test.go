//go:build integration && (linux || darwin)

package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/yazhsab/planext4u-backend/internal/erasurepolicy"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/mediawriterfence"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/photorecoveryfixture"
)

func TestPostgresTerminalPhotoInspection(t *testing.T) {
	dsn := os.Getenv("TERMINAL_PHOTO_INSPECTION_DATABASE_TEST_URL")
	if dsn == "" {
		t.Skip("requires an owned disposable local database")
	}
	target, err := url.Parse(dsn)
	if err != nil || target.Hostname() != "127.0.0.1" || !strings.HasPrefix(target.Path, "/p4u_media_restore_terminal_") {
		t.Fatal("terminal photo fixture requires an owned disposable local database")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	root, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal("local database unavailable")
	}
	defer root.Close(context.Background())
	all, err := migrations.Discover("../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	runner, err := migrations.NewRunner(root)
	if err != nil {
		t.Fatal("terminal fixture migrations unavailable", err)
	}
	if err := runner.Up(ctx, all, "all"); err != nil {
		t.Fatal("terminal fixture migrations failed", err)
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := root.Exec(ctx, sql, args...); err != nil {
			t.Fatal("terminal photo fixture write failed", err)
		}
	}
	f := photoFixtureSource(t, true, false)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	b := f.binding
	asset, owner, task, evidence := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	catalog, originalSHA := erasurepolicy.CatalogFingerprint(), strings.Repeat("a", 64)
	login, password := "terminal_"+strings.ReplaceAll(uuid.NewString(), "-", ""), uuid.NewString()
	quoted := pgx.Identifier{login}.Sanitize()
	exec("CREATE ROLE " + quoted + " LOGIN NOINHERIT NOSUPERUSER NOCREATEROLE NOCREATEDB NOREPLICATION NOBYPASSRLS PASSWORD '" + password +
		"'; GRANT planext4u_media_owner TO " + quoted + " WITH INHERIT FALSE, SET TRUE")
	defer func() {
		cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer stop()
		owner, err := pgx.Connect(cleanup, dsn)
		if err != nil {
			t.Error("terminal fixture cleanup connection unavailable", err)
			return
		}
		defer owner.Close(cleanup)
		if _, err := owner.Exec(cleanup, "DROP ROLE "+quoted); err != nil {
			t.Error("terminal fixture login cleanup failed", err)
		}
	}()
	target.User = url.UserPassword(login, password)
	if err := os.WriteFile(f.config.databaseURLFile, []byte(target.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	f.env["DATABASE_NAME"], f.env["DATABASE_LOGIN_ROLE"] = strings.TrimPrefix(target.Path, "/"), login
	f.env["RECOVERY_ROLE_ARN"], f.env["RECOVERY_WRITERS_FENCED"] = "arn:aws:iam::123456789012:role/terminal-recovery", "true"
	f.env["TERMINAL_INSPECTION_ENABLED"], f.env["TERMINAL_DRAIN_SECONDS"] = "true", "1"
	f.env["TERMINAL_ASSET_ID"], f.env["TERMINAL_POLICY_EVIDENCE_ID"], f.env["TERMINAL_CATALOG_SHA256"], f.env["TERMINAL_POLICY_REVISION"] = asset, evidence, catalog, "1"
	f.env["PROVIDER_FENCE_SCOPE_FILE"], f.env["PROVIDER_VERSION_INVENTORY_FILE"] = filepath.Join(dir, "scope"), filepath.Join(dir, "inventory")
	delete(f.env, "BARRIER_SEAL_FILE")
	exec(`INSERT INTO media.delivery_photo_storage_namespaces(id,tenant_id,country,descriptor_sha256,provisioned_at)
		VALUES($1,$2,'IN',$3,clock_timestamp()-interval '5 minutes')`, b.GenerationID, b.TenantID, f.pin.Scope.NamespaceSHA256)
	exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'fixture',$1,now()-interval '7 days')`, owner, b.TenantID.String())
	exec(`INSERT INTO identity.account_deletion_requests(id,identity_id,status,requested_at,effective_at)
		VALUES($1,$2,'SCHEDULED',now()-interval '5 days',now()-interval '3 days')`, uuid.NewString(), owner)
	registry := func(country, kind, entity, subject, field string, revision int, active bool, terms any) {
		t.Helper()
		exec(`INSERT INTO configuration.erasure_registry_versions(tenant_id,jurisdiction,kind,entity_id,revision,
			active,subject_id,field_id,evidence_id,terms,change_id,fingerprint,action,issuing_country,requested_by,approved_by,created_at)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10::jsonb,$11,repeat('c',64),'SYNTHETIC','IN',$12,$13,clock_timestamp())`,
			b.TenantID, country, kind, entity, revision, active, subject, field, evidence, terms, uuid.NewString(), uuid.NewString(), uuid.NewString())
		exec(`INSERT INTO configuration.erasure_registry_heads(tenant_id,jurisdiction,kind,entity_id,revision)
			VALUES($1,$2,$3,$4,$5) ON CONFLICT (tenant_id,jurisdiction,kind,entity_id) DO UPDATE SET revision=excluded.revision`,
			b.TenantID, country, kind, entity, revision)
	}
	registry("IN", "EVIDENCE", evidence, "", "", 1, true, map[string]any{})
	registry("IN", "POLICY", "account-erasure", "", "", 1, true, map[string]any{"catalog_fingerprint": catalog,
		"rules": []any{map[string]any{"field_id": "media.private_assets", "trigger": "EFFECTIVE_ACCOUNT_DELETION", "decision": "ERASE", "retention_days": 0}}})
	requireApplied := func(query string, args ...any) {
		t.Helper()
		var applied bool
		if err := root.QueryRow(ctx, query, args...).Scan(&applied); err != nil || !applied {
			t.Fatal("terminal fixture lifecycle command failed", err)
		}
	}
	grant := func(id string) {
		requireApplied(`SELECT media.create_delivery_photo_upload($1,'IN',$2,$3,$4,$5,$6,'image/jpeg',$7,$8,
			statement_timestamp()-interval '58 seconds',statement_timestamp()+interval '2 seconds')`,
			b.TenantID, owner, task, id, b.GenerationID, f.pin.Scope.NamespaceSHA256, originalSHA, 35)
	}
	rejected, token := uuid.NewString(), uuid.New()
	grant(asset)
	grant(rejected)
	root, earlierQueue := cloneTerminalPhotoDatabase(t, ctx, root, "_before_queue")
	defer root.Close(context.Background())
	requireApplied(`SELECT media.queue_delivery_photo_upload($1,'IN',$2,$3,$4,$5,$6,'recorded-original')`,
		b.TenantID, owner, task, rejected, b.GenerationID, f.pin.Scope.NamespaceSHA256)
	root, earlierScan := cloneTerminalPhotoDatabase(t, ctx, root, "_before_scan")
	defer root.Close(context.Background())
	exec(`UPDATE media.processing_jobs SET attempts=attempts+1,lease_token=$2,lease_until=clock_timestamp()+interval '30 seconds' WHERE asset_id=$1`, rejected, token)
	requireApplied(`SELECT media.close_delivery_photo_upload($1,'IN',$2,$3,$4,$5,$6,2,$7,'REJECTED','SCAN_REJECTED')`,
		b.TenantID, owner, task, rejected, b.GenerationID, f.pin.Scope.NamespaceSHA256, token)
	f.env["TERMINAL_CUTOFF_AT"] = time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano)
	wirePath := filepath.Join(dir, "synthetic-storage")
	cfg := media.S3PhotoBundleRecoveryConfig{Binding: b, RecoveryRoleARN: f.env["RECOVERY_ROLE_ARN"], RecoveryWritersFenced: true}
	openCalls := 0
	var probeFencedWriter func()
	open := func(ctx context.Context, current media.S3PhotoBundleRecoveryConfig, role string) (terminalPhotoReader, error) {
		openCalls++
		if probeFencedWriter != nil {
			probeFencedWriter()
		}
		base, err := photorecoveryfixture.Config(ctx, wirePath, current.Binding)
		if err != nil {
			return nil, err
		}
		return media.NewS3TerminalPhotoInventoryReader(ctx, base, current, role, time.Now)
	}
	clock := time.Now
	providerLoads := 0
	command := func(phase string, want int) originalRecoveryResult {
		t.Helper()
		var stdout, stderr bytes.Buffer
		code := runTerminalPhotoOperation(ctx, phase, func(key string) string { return f.env[key] }, &stdout, &stderr,
			terminalPhotoDependencies{openReader: open, clock: clock, loadAWS: func(ctx context.Context, binding media.DeliveryPhotoStorageBinding) (aws.Config, error) {
				providerLoads++
				return photorecoveryfixture.Config(ctx, wirePath, binding)
			}})
		if code != want {
			t.Fatalf("%s returned %d, want %d (%s)", phase, code, want, stderr.String())
		}
		for _, locator := range []string{asset, owner, task, b.OriginalBucket, b.ProcessedBucket, "orphan-version", password} {
			if strings.Contains(stdout.String()+stderr.String(), locator) {
				t.Fatal("private terminal photo locator appeared on a stream")
			}
		}
		var result originalRecoveryResult
		if want == 3 && (json.Unmarshal(stdout.Bytes(), &result) != nil || stderr.Len() != 0) ||
			want != 3 && stdout.Len() != 0 {
			t.Fatal("terminal inspection output is inconsistent")
		}
		return result
	}
	command("describe-terminal-photo", 1)
	root, earlier := cloneTerminalPhotoDatabase(t, ctx, root, "_before_close")
	defer root.Close(context.Background())
	exec(`SELECT pg_sleep(2.05)`)
	var expired int
	if err := root.QueryRow(ctx, `SELECT media.expire_abandoned_delivery_photo_grants($1,$2,$3)`, b.TenantID, b.GenerationID, f.pin.Scope.NamespaceSHA256).Scan(&expired); err != nil || expired != 1 {
		t.Fatal("abandoned grant expiry missing", expired, err)
	}
	var cutoff time.Time
	if err := root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&cutoff); err != nil {
		t.Fatal(err)
	}
	f.env["TERMINAL_CUTOFF_AT"] = cutoff.UTC().Format(time.RFC3339Nano)
	exec(`SELECT pg_sleep(1.05)`)
	f.env["TERMINAL_ASSET_ID"], f.env["PROVIDER_FENCE_SCOPE_FILE"] = rejected, filepath.Join(dir, "rejected-scope")
	if result := command("describe-terminal-photo", 3); result.Status != "TERMINAL_SCOPE_WRITTEN" || openCalls != 0 {
		t.Fatal("closed rejected processing job could not produce a scope")
	}
	f.env["TERMINAL_ASSET_ID"], f.env["PROVIDER_FENCE_SCOPE_FILE"] = asset, filepath.Join(dir, "scope")
	if result := command("describe-terminal-photo", 3); result.Status != "TERMINAL_SCOPE_WRITTEN" || openCalls != 0 {
		t.Fatal("scope description contacted storage")
	}
	var scope mediawriterfence.TerminalPhotoScope
	scopeBody, err := os.ReadFile(f.env["PROVIDER_FENCE_SCOPE_FILE"])
	if err != nil || json.Unmarshal(scopeBody, &scope) != nil || !scope.Valid() {
		t.Fatal("terminal fence scope unavailable", err)
	}
	key := b.KeyPrefix + owner + "/media/" + asset
	state := photorecoveryfixture.State{Config: cfg, Reader: f.env["READ_ROLE_ARN"], Objects: []photorecoveryfixture.Object{
		{Kind: "ORIGINAL", Key: key},
		{Kind: "PROCESSED", Key: key + "/" + media.PrivateProcessingVersion + "/" + originalSHA, ContentType: "image/jpeg", SizeBytes: 30, SHA256: strings.Repeat("b", 64),
			History: []media.ObjectVersionEntry{{VersionID: "orphan-version", LastModified: cutoff.Add(-time.Second)},
				{VersionID: "terminal-marker", DeleteMarker: true, LastModified: cutoff}}, HeldVersion: "orphan-version"},
	}}
	if err := photorecoveryfixture.Save(wirePath, state); err != nil {
		t.Fatal(err)
	}
	f.env["PROVIDER_FENCE_FILE"], f.env["PROVIDER_FENCE_PUBLIC_KEY_FILE"] = filepath.Join(dir, "fence"), filepath.Join(dir, "issuer")
	issuer := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{31}, 32))
	if err := os.WriteFile(f.env["PROVIDER_FENCE_PUBLIC_KEY_FILE"], issuer.Public().(ed25519.PublicKey), 0o600); err != nil {
		t.Fatal(err)
	}
	sign := func(s mediawriterfence.TerminalPhotoScope) {
		t.Helper()
		now := clock().UTC()
		att := mediawriterfence.TerminalPhotoAttestation{Scope: s, FenceActivatedAt: now.Add(-2 * time.Second), DrainedAt: now.Add(-time.Second),
			IssuedAt: now, ExpiresAt: now.Add(2 * time.Minute), PriorWritersDrained: true, ConfigurationLocked: true}
		body, err := att.SigningBytes()
		if err != nil {
			t.Fatal(err)
		}
		envelope, err := json.Marshal(mediawriterfence.TerminalPhotoEnvelope{Attestation: att, Signature: hex.EncodeToString(ed25519.Sign(issuer, body))})
		if err != nil || os.WriteFile(f.env["PROVIDER_FENCE_FILE"], envelope, 0o600) != nil {
			t.Fatal("fixture attestation unavailable", err)
		}
	}
	wrong := scope
	wrong.ProcessedObjectKeySHA256 = strings.Repeat("f", 64)
	sign(wrong)
	command("inspect-terminal-photo", 1)
	if openCalls != 0 {
		t.Fatal("mismatched signed scope reached storage")
	}
	sign(scope)
	hold := uuid.NewString()
	registry("GLOBAL", "HOLD", hold, owner, "*", 1, true, map[string]any{})
	command("inspect-terminal-photo", 1)
	if openCalls != 0 {
		t.Fatal("account hold reached storage")
	}
	registry("GLOBAL", "HOLD", hold, owner, "*", 2, false, map[string]any{})
	command("inspect-terminal-photo", 1)
	if openCalls != 1 {
		t.Fatal("provider hold was not observed")
	}
	if _, err := os.Lstat(f.env["PROVIDER_VERSION_INVENTORY_FILE"]); !os.IsNotExist(err) {
		t.Fatal("provider hold produced evidence", err)
	}
	state, err = photorecoveryfixture.Load(wirePath)
	if err != nil {
		t.Fatal(err)
	}
	state.Objects[1].HeldVersion = ""
	if err := photorecoveryfixture.Save(wirePath, state); err != nil {
		t.Fatal(err)
	}
	inspection, retry := command("inspect-terminal-photo", 3), command("inspect-terminal-photo", 3)
	body, err := os.ReadFile(f.env["PROVIDER_VERSION_INVENTORY_FILE"])
	sum := sha256.Sum256(body)
	var report terminalPhotoInventoryDocument
	if err != nil || json.Unmarshal(body, &report) != nil || report.Scope != scope ||
		report.Inventory.Original.Versions == nil || len(report.Inventory.Original.Versions) != 0 ||
		len(report.Inventory.Processed.Versions) != 2 || report.Inventory.Processed.CurrentVersionID != "terminal-marker" ||
		inspection.Status != "TERMINAL_INVENTORY_WRITTEN" || inspection.InventorySHA256 != hex.EncodeToString(sum[:]) ||
		retry.InventorySHA256 != inspection.InventorySHA256 {
		t.Fatal("terminal inventory evidence did not survive exact retry", err)
	}
	state, err = photorecoveryfixture.Load(wirePath)
	if err != nil || state.Puts != 0 || state.Deletes != 0 {
		t.Fatal("read-only terminal inspection changed the provider", err)
	}
	if report.Format != "P4U_TERMINAL_PHOTO_INVENTORY_V1" || report.Evidence.ReferenceProof != "" {
		t.Fatal("legacy inspection claimed cross-owner proof")
	}

	f.env["TERMINAL_REFERENCE_PROOF_ENABLED"] = "true"
	f.env["PROVIDER_FENCE_SCOPE_FILE"] = filepath.Join(dir, "reference-scope")
	f.env["PROVIDER_VERSION_INVENTORY_FILE"] = filepath.Join(dir, "reference-inventory")
	callsBeforeProof := openCalls
	describeProof := func(want int) {
		t.Helper()
		fenceFile, issuerFile := f.env["PROVIDER_FENCE_FILE"], f.env["PROVIDER_FENCE_PUBLIC_KEY_FILE"]
		delete(f.env, "PROVIDER_FENCE_FILE")
		delete(f.env, "PROVIDER_FENCE_PUBLIC_KEY_FILE")
		defer func() {
			f.env["PROVIDER_FENCE_FILE"], f.env["PROVIDER_FENCE_PUBLIC_KEY_FILE"] = fenceFile, issuerFile
		}()
		command("describe-terminal-photo", want)
	}
	describeProof(3)
	proof, err := os.ReadFile(f.env["PROVIDER_FENCE_SCOPE_FILE"])
	var proofScope mediawriterfence.TerminalPhotoScope
	if err != nil || json.Unmarshal(proof, &proofScope) != nil || !proofScope.Valid() ||
		proofScope.TerminalEvidenceSHA256 == scope.TerminalEvidenceSHA256 {
		t.Fatal("the scope did not bind its reference proof", err)
	}
	command("inspect-terminal-photo", 1)
	if openCalls != callsBeforeProof {
		t.Fatal("an older scope authorized access to the reference-proof inventory")
	}
	sign(proofScope)

	foreignTenant, foreignSubject := uuid.NewString(), uuid.NewString()
	legacyUUID := "urn:uuid:" + strings.ToUpper(asset)
	keyReplay := "terminal-photo-source-" + uuid.NewString()
	exec(`ALTER TABLE fulfillment.idempotency_records DISABLE TRIGGER private_delivery_replay_write_fence`)
	exec(`INSERT INTO fulfillment.idempotency_records
		(tenant_id,country,subject_id,operation,idempotency_key,request_fingerprint,response_payload,created_at)
		VALUES ($1,'NG',$2,'legacy',$3,repeat('a',64),jsonb_build_object('pod_signature_asset_id',$4::text),now())`,
		foreignTenant, foreignSubject, keyReplay, legacyUUID)
	exec(`ALTER TABLE fulfillment.idempotency_records ENABLE ALWAYS TRIGGER private_delivery_replay_write_fence`)
	describeProof(1)
	exec(`DELETE FROM fulfillment.idempotency_records WHERE idempotency_key=$1`, keyReplay)
	exec(`INSERT INTO ordering.idempotency_records
		(tenant_id,country,customer_identity_id,idempotency_key,request_fingerprint,response_payload,created_at)
		VALUES ($1,'NG',$2,$3,repeat('a',64),jsonb_build_object('proof',jsonb_build_object('photo_asset_id',$4::text)),now())`,
		foreignTenant, foreignSubject, keyReplay, legacyUUID)
	describeProof(1)
	exec(`DELETE FROM ordering.idempotency_records WHERE idempotency_key=$1`, keyReplay)
	exec(`INSERT INTO commerce.checkout_commands
		(tenant_id,country,customer_identity_id,command_type,idempotency_key,request_fingerprint,response_payload,created_at)
		VALUES ($1,'NG',$2,'QUOTE',$3,repeat('a',64),jsonb_build_object('proof',jsonb_build_object('photo_asset_id',$4::text)),now())`,
		foreignTenant, foreignSubject, keyReplay, legacyUUID)
	describeProof(1)
	exec(`DELETE FROM commerce.checkout_commands WHERE idempotency_key=$1`, keyReplay)

	bookingReplay := `INSERT INTO booking.idempotency_records
		(tenant_id,country,subject_id,idempotency_key,request_fingerprint,response_payload,created_at)
		VALUES ($1,'NG',$2,$3,repeat('a',64),jsonb_build_object('completion_evidence',jsonb_build_object('photo_asset_id',$4::text)),now())`
	exec(bookingReplay, foreignTenant, foreignSubject, keyReplay, legacyUUID)
	command("inspect-terminal-photo", 1)
	exec(`DELETE FROM booking.idempotency_records WHERE idempotency_key=$1`, keyReplay)

	// An uncommitted malformed replay must prevent proof even before it is
	// visible in the reader's PostgreSQL statement snapshot.
	writer, err := root.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback(ctx)
	if _, err := writer.Exec(ctx, bookingReplay, foreignTenant, foreignSubject, keyReplay, "invalid-photo"); err != nil {
		t.Fatal(err)
	}
	describeProof(1)
	if err := writer.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	exec(`ALTER TABLE commerce.checkout_commands DISABLE TRIGGER terminal_delivery_photo_ambiguity_fence`)
	command("inspect-terminal-photo", 1)
	exec(`ALTER TABLE commerce.checkout_commands ENABLE ALWAYS TRIGGER terminal_delivery_photo_ambiguity_fence`)
	if openCalls != callsBeforeProof {
		t.Fatal("a blocked owner proof contacted storage")
	}

	// Once the provider reader opens, the exact reference fence must reject
	// a concurrent writer and still admit an unrelated valid record.
	probeFencedWriter = func() {
		_, err := root.Exec(ctx, bookingReplay, foreignTenant, foreignSubject, keyReplay, legacyUUID)
		var postgres *pgconn.PgError
		if !errors.As(err, &postgres) || postgres.Code != "40001" {
			t.Fatal("a concurrent writer was not fenced from the target", err)
		}
		exec(bookingReplay, foreignTenant, foreignSubject, keyReplay, uuid.NewString())
		exec(`DELETE FROM booking.idempotency_records WHERE idempotency_key=$1`, keyReplay)
	}
	proven := command("inspect-terminal-photo", 3)
	body, err = os.ReadFile(f.env["PROVIDER_VERSION_INVENTORY_FILE"])
	sum = sha256.Sum256(body)
	if err != nil || json.Unmarshal(body, &report) != nil || report.Scope != proofScope ||
		report.Format != "P4U_TERMINAL_PHOTO_INVENTORY_V2" || report.Evidence.ReferenceProof != media.TerminalPhotoReferenceProofVersion ||
		proven.InventorySHA256 != hex.EncodeToString(sum[:]) || command("inspect-terminal-photo", 3).InventorySHA256 != proven.InventorySHA256 {
		t.Fatal("reference-proof inventory did not survive an exact retry", err)
	}
	state, err = photorecoveryfixture.Load(wirePath)
	if err != nil || state.Puts != 0 || state.Deletes != 0 {
		t.Fatal("reference-proof inspection changed the provider", err)
	}
	const planPhase = "plan-terminal-photo-erasure"
	command(planPhase, 2)
	f.env["TERMINAL_ERASURE_PLAN_ENABLED"] = "true"
	f.env["TERMINAL_ERASURE_PLAN_FILE"] = filepath.Join(dir, "terminal-erasure-plan")
	f.env["TERMINAL_ERASURE_APPROVAL_FILE"] = filepath.Join(dir, "terminal-review")
	f.env["TERMINAL_ERASURE_APPROVAL_PUBLIC_KEY_FILE"] = filepath.Join(dir, "terminal-reviewer")
	reviewer := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{46}, 32))
	writePrivate := func(path string, value []byte) {
		t.Helper()
		if err := os.WriteFile(path, value, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writePrivate(f.env["TERMINAL_ERASURE_APPROVAL_PUBLIC_KEY_FILE"], reviewer.Public().(ed25519.PublicKey))
	fenceBody, err := os.ReadFile(f.env["PROVIDER_FENCE_FILE"])
	if err != nil {
		t.Fatal(err)
	}
	fenceDigest := sha256.Sum256(fenceBody)
	approvedAt := time.Now().UTC()
	approval := mediawriterfence.TerminalPhotoErasureApproval{
		ApprovalID: uuid.NewString(), Scope: proofScope, VersionInventorySHA256: proven.InventorySHA256,
		WriterFenceSHA256: hex.EncodeToString(fenceDigest[:]), IssuedAt: approvedAt, ExpiresAt: approvedAt.Add(40 * time.Second),
	}
	signReview := func(a mediawriterfence.TerminalPhotoErasureApproval, key ed25519.PrivateKey) []byte {
		t.Helper()
		message, err := a.SigningBytes()
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := json.Marshal(mediawriterfence.TerminalPhotoErasureEnvelope{
			Approval: a, Signature: hex.EncodeToString(ed25519.Sign(key, message)),
		})
		if err != nil {
			t.Fatal(err)
		}
		writePrivate(f.env["TERMINAL_ERASURE_APPROVAL_FILE"], encoded)
		return encoded
	}
	callsBeforePlan := openCalls
	stale := approval
	stale.WriterFenceSHA256 = strings.Repeat("f", 64)
	signReview(stale, reviewer)
	command(planPhase, 1)
	drifted := approval
	drifted.VersionInventorySHA256 = strings.Repeat("f", 64)
	signReview(drifted, reviewer)
	command(planPhase, 1)
	extended := approval
	extended.ExpiresAt = approvedAt.Add(3 * time.Minute)
	signReview(extended, reviewer)
	command(planPhase, 1)
	early := approval
	early.IssuedAt = approvedAt.Add(-time.Minute)
	signReview(early, reviewer)
	command(planPhase, 1)
	writePrivate(f.env["TERMINAL_ERASURE_APPROVAL_PUBLIC_KEY_FILE"], issuer.Public().(ed25519.PublicKey))
	signReview(approval, issuer)
	command(planPhase, 1)
	writePrivate(f.env["TERMINAL_ERASURE_APPROVAL_PUBLIC_KEY_FILE"], reviewer.Public().(ed25519.PublicKey))
	approvalBytes := signReview(approval, reviewer)
	if openCalls != callsBeforePlan {
		t.Fatal("unapproved plan contacted storage")
	}

	probeFencedWriter = func() {
		// A new inode containing identical review bytes is still a replacement.
		path := f.env["TERMINAL_ERASURE_APPROVAL_FILE"]
		writePrivate(path+".new", approvalBytes)
		if err := os.Rename(path+".new", path); err != nil {
			t.Fatal(err)
		}
	}
	command(planPhase, 1)
	probeFencedWriter = nil
	if _, err := os.Lstat(f.env["TERMINAL_ERASURE_PLAN_FILE"]); !os.IsNotExist(err) {
		t.Fatal("replaced approval published a plan", err)
	}

	live := state
	live.Objects = append([]photorecoveryfixture.Object(nil), state.Objects...)
	live.Objects[1].History = append(append([]media.ObjectVersionEntry(nil), state.Objects[1].History...),
		media.ObjectVersionEntry{VersionID: "unreviewed-version", LastModified: cutoff.Add(-2 * time.Second)})
	if err := photorecoveryfixture.Save(wirePath, live); err != nil {
		t.Fatal(err)
	}
	command(planPhase, 1)
	if _, err := os.Lstat(f.env["TERMINAL_ERASURE_PLAN_FILE"]); !os.IsNotExist(err) {
		t.Fatal("unreviewed storage history published a plan", err)
	}
	if err := photorecoveryfixture.Save(wirePath, state); err != nil {
		t.Fatal(err)
	}
	result, exactRetry := command(planPhase, 3), command(planPhase, 3)
	planBytes, err := os.ReadFile(f.env["TERMINAL_ERASURE_PLAN_FILE"])
	var plan terminalPhotoErasurePlan
	planDigest, approvalDigest := sha256.Sum256(planBytes), sha256.Sum256(approvalBytes)
	if err != nil || json.Unmarshal(planBytes, &plan) != nil || plan.Format != terminalPhotoErasurePlanFormat ||
		plan.Scope != proofScope || plan.ApprovalID != approval.ApprovalID ||
		plan.ApprovalEnvelopeSHA256 != hex.EncodeToString(approvalDigest[:]) ||
		plan.WriterFenceSHA256 != approval.WriterFenceSHA256 || plan.VersionInventorySHA256 != proven.InventorySHA256 ||
		plan.Original != (terminalPhotoPlanCounts{}) || plan.Processed != (terminalPhotoPlanCounts{PayloadVersions: 1, DeleteMarkers: 1}) ||
		result.Status != "TERMINAL_ERASURE_PLAN_WRITTEN" || result.InventorySHA256 != proven.InventorySHA256 ||
		result.ProofSHA256 != hex.EncodeToString(planDigest[:]) || exactRetry.ProofSHA256 != result.ProofSHA256 {
		t.Fatal("independently approved exact plan did not survive retry", err)
	}
	state, err = photorecoveryfixture.Load(wirePath)
	if err != nil || state.Puts != 0 || state.Deletes != 0 {
		t.Fatal("approved terminal planning changed the provider", err)
	}
	renew := func() {
		clock = func() time.Time { return approval.ExpiresAt.Add(time.Second) }
	}
	renewReview := func(reviewKey ed25519.PrivateKey) {
		sign(proofScope)
		fenceBody, err := os.ReadFile(f.env["PROVIDER_FENCE_FILE"])
		if err != nil {
			t.Fatal(err)
		}
		fresh := approval
		fresh.ApprovalID = uuid.NewString()
		fresh.WriterFenceSHA256 = terminalPhotoDigest(fenceBody)
		fresh.IssuedAt = clock().UTC()
		fresh.ExpiresAt = fresh.IssuedAt.Add(time.Minute)
		writePrivate(f.env["TERMINAL_ERASURE_APPROVAL_PUBLIC_KEY_FILE"], reviewKey.Public().(ed25519.PublicKey))
		signReview(fresh, reviewKey)
	}
	exerciseTerminalPhotoExactErasure(t, ctx, f, wirePath, state, result, command, &providerLoads, renew, renewReview, reviewer)
	root, restored := cloneTerminalPhotoDatabase(t, ctx, root, "_after_close")
	defer root.Close(context.Background())
	exerciseTerminalPhotoOwnerReconciliation(t, ctx, f, root, *target, earlier, restored, wirePath, asset, proven.InventorySHA256)
	exerciseQueuedTerminalPhotoReplay(t, ctx, f, root, *target, []string{earlierScan, earlierQueue}, restored, rejected, evidence, catalog, cutoff.UTC())
	t.Logf("terminal inspection qualified with %d synthetic SDK requests before any mutation", state.Requests)
}
