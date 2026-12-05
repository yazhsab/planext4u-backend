//go:build integration && (linux || darwin)

package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/erasurepolicy"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/mediawriterfence"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
)

func TestPostgresLegacyTerminalPhotoProvenance(t *testing.T) {
	dsn := os.Getenv("LEGACY_PHOTO_PROVENANCE_DATABASE_TEST_URL")
	if dsn == "" {
		t.Skip("requires an owned disposable local database")
	}
	target, err := url.Parse(dsn)
	if err != nil || target.Hostname() != "127.0.0.1" || !strings.HasPrefix(target.Path, "/p4u_media_restore_legacy_") {
		t.Fatal("legacy photo provenance requires an owned disposable local database")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal("fixture PostgreSQL unavailable")
	}
	defer func() { _ = admin.Close(context.Background()) }()
	all, err := migrations.Discover("../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	runner, err := migrations.NewRunner(admin)
	if err != nil {
		t.Fatal(err)
	}
	if err := runner.Up(ctx, all, "all"); err != nil {
		t.Fatal(err)
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := admin.Exec(ctx, sql, args...); err != nil {
			t.Fatal("legacy photo fixture write failed", err)
		}
	}
	f := photoFixtureSource(t, true, false)
	binding := media.LegacyPhotoStorageBinding{
		GenerationID: f.binding.GenerationID, TenantID: f.binding.TenantID, Country: "IN",
		Partition: "aws", AccountID: "123456789012", Region: "ap-south-1", Bucket: "p4u-archived-legacy",
		ReaderRole: "arn:aws:iam::123456789012:role/legacy-inspection",
	}
	sum, err := binding.Fingerprint()
	if err != nil {
		t.Fatal(err)
	}
	f.pin.Scope.NamespaceSHA256 = sum
	writeFixturePin(t, f.config.pinFile, f.pin)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write := func(path string, data []byte) {
		t.Helper()
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeJSON := func(path string, body any) {
		t.Helper()
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		write(path, data)
	}
	login, password := "legacy_"+strings.ReplaceAll(uuid.NewString(), "-", ""), uuid.NewString()
	role := pgx.Identifier{login}.Sanitize()
	exec("CREATE ROLE " + role + " LOGIN NOINHERIT NOSUPERUSER NOCREATEROLE NOCREATEDB NOREPLICATION NOBYPASSRLS PASSWORD '" + password +
		"'; GRANT planext4u_media_owner TO " + role + " WITH INHERIT FALSE, SET TRUE")
	defer func() {
		stop, done := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer done()
		if _, err := admin.Exec(stop, "DROP ROLE "+role); err != nil {
			t.Error("legacy fixture login cleanup failed", err)
		}
	}()
	target.User = url.UserPassword(login, password)
	write(f.config.databaseURLFile, []byte(target.String()))
	f.env["DATABASE_NAME"], f.env["DATABASE_LOGIN_ROLE"] = strings.TrimPrefix(target.Path, "/"), login
	delete(f.env, "BARRIER_SEAL_FILE")
	now := time.Now().UTC().Truncate(time.Second)
	created, cutoff := now.Add(-48*time.Hour), now.Add(-25*time.Hour)
	expires, changed := created.Add(5*time.Minute), created.Add(10*time.Minute)
	asset, expired, owner, task, policyEvidence := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	checksum, catalog := strings.Repeat("a", 64), erasurepolicy.CatalogFingerprint()
	objectKey := func(asset string) string {
		return "tenants/" + binding.TenantID.String() + "/owners/" + owner + "/media/" + asset
	}
	rootKey := objectKey(asset)
	processed := rootKey + "/" + media.PrivateProcessingVersion + "/" + checksum
	exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at)
		VALUES($1,$2,'fixture',$1,now()-interval '7 days')`, owner, binding.TenantID.String())
	exec(`INSERT INTO identity.account_deletion_requests(id,identity_id,status,requested_at,effective_at)
		VALUES($1,$2,'SCHEDULED',now()-interval '5 days',now()-interval '3 days')`, uuid.NewString(), owner)
	registry := func(country, kind, entity, subject, field string, revision int, active bool, terms any) {
		t.Helper()
		exec(`INSERT INTO configuration.erasure_registry_versions(tenant_id,jurisdiction,kind,entity_id,revision,
			active,subject_id,field_id,evidence_id,terms,change_id,fingerprint,action,issuing_country,requested_by,approved_by,created_at)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10::jsonb,$11,repeat('c',64),'SYNTHETIC','IN',$12,$13,clock_timestamp())`,
			binding.TenantID, country, kind, entity, revision, active, subject, field, policyEvidence, terms, uuid.NewString(), uuid.NewString(), uuid.NewString())
		exec(`INSERT INTO configuration.erasure_registry_heads(tenant_id,jurisdiction,kind,entity_id,revision)
			VALUES($1,$2,$3,$4,$5) ON CONFLICT (tenant_id,jurisdiction,kind,entity_id) DO UPDATE SET revision=excluded.revision`,
			binding.TenantID, country, kind, entity, revision)
	}
	registry("IN", "EVIDENCE", policyEvidence, "", "", 1, true, map[string]any{})
	registry("IN", "POLICY", "account-erasure", "", "", 1, true, map[string]any{"catalog_fingerprint": catalog,
		"rules": []any{map[string]any{"field_id": "media.private_assets", "trigger": "EFFECTIVE_ACCOUNT_DELETION", "decision": "ERASE", "retention_days": 1}}})
	seed := func(id, status, state string, source *string, completed *time.Time, revision int) {
		t.Helper()
		exec(`INSERT INTO media.assets(id,tenant_id,country,owner_id,resource_id,object_key,content_type,size_bytes,checksum_sha256,
			status,classification,purpose,lifecycle_state,created_at,updated_at,upload_expires_at,version,processing_source_sha256)
			VALUES($1,$2,'IN',$3,$4,$5,'image/jpeg',40,$6,$7,'CONFIDENTIAL','DELIVERY_PHOTO',$8,$9,$10,$11,$12,$13)`,
			id, binding.TenantID, owner, task, objectKey(id), checksum, status, state, created, changed, expires, revision, source)
		exec(`INSERT INTO media.upload_sessions(id,asset_id,expires_at,created_at,completed_at) VALUES($1,$1,$2,$3,$4)`,
			id, expires, created, completed)
	}
	queued := created.Add(time.Minute)
	seed(asset, "PENDING", "PENDING_UPLOAD", nil, nil, 1)
	exec(`UPDATE media.assets SET updated_at=created_at WHERE id=$1`, asset)
	seed(expired, "DELETED", "EXPIRED", nil, nil, 3)
	admin, preJobName := cloneTerminalPhotoDatabase(t, ctx, admin, "_p")
	exec(`UPDATE media.assets SET lifecycle_state='PENDING_SCAN',version=2,processing_source_sha256=$2,updated_at=$3 WHERE id=$1`, asset, checksum, changed)
	exec(`UPDATE media.upload_sessions SET completed_at=$2 WHERE id=$1`, asset, queued)
	exec(`INSERT INTO media.processing_jobs(asset_id,tenant_id,country,owner_id,attempts,next_attempt_at,completed_at,created_at)
		VALUES($1,$2,'IN',$3,0,$4,NULL,$4)`, asset, binding.TenantID, owner, queued)
	admin, earlierName := cloneTerminalPhotoDatabase(t, ctx, admin, "_o")
	exec(`UPDATE media.assets SET status='QUARANTINED',lifecycle_state='REJECTED',version=3 WHERE id=$1`, asset)
	due := queued.Add(12 * time.Second)
	exec(`UPDATE media.processing_jobs SET completed_at=$2,next_attempt_at=$3,attempts=2 WHERE asset_id=$1`, asset, changed, due)
	admin, closedName := cloneTerminalPhotoDatabase(t, ctx, admin, "_c")
	f.env["LEGACY_PHOTO_PROVENANCE_ENABLED"] = "true"
	f.env["TERMINAL_ASSET_ID"], f.env["TERMINAL_POLICY_EVIDENCE_ID"], f.env["TERMINAL_CATALOG_SHA256"] = asset, policyEvidence, catalog
	f.env["TERMINAL_POLICY_REVISION"], f.env["TERMINAL_DRAIN_SECONDS"], f.env["TERMINAL_CUTOFF_AT"] = "1", "1", cutoff.Format(time.RFC3339Nano)
	bindingPath, archivePath := filepath.Join(dir, "binding"), filepath.Join(dir, "archive")
	reviewPath, expiredReviewPath, resultPath := filepath.Join(dir, "review"), filepath.Join(dir, "expired-review"), filepath.Join(dir, "provenance")
	f.env["LEGACY_STORAGE_BINDING_FILE"], f.env["LEGACY_STORAGE_ARCHIVE_FILE"], f.env["LEGACY_PROVENANCE_OUTPUT_FILE"] = bindingPath, archivePath, reviewPath
	archive := []byte("synthetic deploy history from an independent archive")
	writeJSON(bindingPath, binding)
	write(archivePath, archive)
	wire := &legacyPhotoFixtureWire{t: t, binding: binding, root: rootKey, processed: processed, modified: changed}
	loads := 0
	loadAWS := func(ctx context.Context, region string) (aws.Config, error) {
		loads++
		if region != binding.Region {
			t.Fatal("AWS resolution before the pinned region was verified")
		}
		return aws.Config{Region: region, Credentials: credentials.NewStaticCredentialsProvider("PROVENANCE-FIXTURE", "synthetic", ""),
			HTTPClient: &http.Client{Transport: wire}}, nil
	}
	command := func(phase string, want int) originalRecoveryResult {
		t.Helper()
		var out, diag bytes.Buffer
		if code := runLegacyTerminalPhoto(ctx, phase, func(key string) string { return f.env[key] }, &out, &diag, loadAWS, time.Now); code != want {
			t.Fatalf("%s returned %d, want %d (%s)", phase, code, want, diag.String())
		}
		for _, secret := range []string{asset, owner, task, binding.Bucket, rootKey, password} {
			if strings.Contains(out.String()+diag.String(), secret) {
				t.Fatal("private locator appeared on a stream")
			}
		}
		var result originalRecoveryResult
		if want == 3 && (json.Unmarshal(out.Bytes(), &result) != nil || diag.Len() != 0) || want != 3 && out.Len() != 0 {
			t.Fatal("legacy command reported an inconsistent outcome")
		}
		return result
	}
	read := func(path string, target any) []byte {
		t.Helper()
		body, err := os.ReadFile(path)
		if err != nil || json.Unmarshal(body, target) != nil {
			t.Fatal("expected private evidence is unavailable", err)
		}
		return body
	}
	const describe, inspect = "describe-legacy-terminal-photo", "inspect-legacy-terminal-photo"
	f.env["TERMINAL_CUTOFF_AT"] = now.Add(-time.Hour).Format(time.RFC3339Nano)
	command(describe, 1)
	f.env["TERMINAL_CUTOFF_AT"] = cutoff.Format(time.RFC3339Nano)
	command(describe, 3)
	var review legacyTerminalPhotoReview
	read(reviewPath, &review)
	if !review.Scope.Valid() || review.Evidence.Job == nil || review.Evidence.Job.NextAttemptAt == nil ||
		!review.Evidence.Job.NextAttemptAt.Equal(due) || review.Scope.ProcessedKeySHA256 == "" {
		t.Fatal("legacy rejected job is missing from the evidence")
	}
	f.env["TERMINAL_ASSET_ID"], f.env["LEGACY_PROVENANCE_OUTPUT_FILE"] = expired, expiredReviewPath
	command(describe, 3)
	var expiredReview legacyTerminalPhotoReview
	read(expiredReviewPath, &expiredReview)
	if expiredReview.Scope.ProcessedKeySHA256 != "" || expiredReview.Evidence.Job != nil || loads != 0 {
		t.Fatal("unsubmitted grant invented a second key or contacted AWS")
	}
	f.env["TERMINAL_ASSET_ID"], f.env["LEGACY_PROVENANCE_OUTPUT_FILE"] = asset, resultPath
	fencePath, publicPath := filepath.Join(dir, "fence"), filepath.Join(dir, "issuer")
	f.env["LEGACY_PROVENANCE_FILE"], f.env["LEGACY_PROVENANCE_PUBLIC_KEY_FILE"] = fencePath, publicPath
	signer := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{27}, ed25519.SeedSize))
	write(publicPath, signer.Public().(ed25519.PublicKey))
	att := mediawriterfence.LegacyTerminalPhotoAttestation{Scope: review.Scope, CoverageStartedAt: created.Add(-time.Hour),
		CoverageThrough: now, FenceActivatedAt: now.Add(-2 * time.Second), DrainedAt: now.Add(-time.Second),
		IssuedAt: now, ExpiresAt: now.Add(4 * time.Minute), CompleteStorageHistory: true, PriorWritersDrained: true, ConfigurationLocked: true}
	sign := func(att mediawriterfence.LegacyTerminalPhotoAttestation) {
		t.Helper()
		body, err := att.SigningBytes()
		if err != nil {
			t.Fatal(err)
		}
		writeJSON(fencePath, mediawriterfence.LegacyTerminalPhotoEnvelope{Attestation: att, Signature: hex.EncodeToString(ed25519.Sign(signer, body))})
	}
	sign(att)
	write(archivePath, []byte("substituted archive"))
	command(inspect, 1)
	write(archivePath, archive)
	wrong := att
	wrong.Scope.StorageBindingSHA256 = strings.Repeat("f", 64)
	sign(wrong)
	command(inspect, 1)
	sign(att)
	holdID := uuid.NewString()
	registry("GLOBAL", "HOLD", holdID, owner, "*", 1, true, map[string]any{})
	command(inspect, 1)
	registry("GLOBAL", "HOLD", holdID, owner, "*", 2, false, map[string]any{})
	exec(`UPDATE media.processing_jobs SET completed_at=NULL WHERE asset_id=$1`, asset)
	command(inspect, 1)
	exec(`UPDATE media.processing_jobs SET completed_at=$2 WHERE asset_id=$1`, asset, changed)
	exec(`UPDATE media.processing_jobs SET next_attempt_at=$2 WHERE asset_id=$1`, asset, due.Add(time.Second))
	command(inspect, 1)
	exec(`UPDATE media.processing_jobs SET next_attempt_at=$2 WHERE asset_id=$1`, asset, due)
	exec(`INSERT INTO ordering.idempotency_records
		(tenant_id,country,customer_identity_id,idempotency_key,request_fingerprint,response_payload,created_at)
		VALUES ($1,'NG',$2,'legacy-photo-mutation',repeat('a',64),jsonb_build_object('photo_asset_id',$3::text),now())`,
		uuid.NewString(), uuid.NewString(), asset)
	command(inspect, 1)
	exec(`DELETE FROM ordering.idempotency_records WHERE idempotency_key='legacy-photo-mutation'`)
	if loads != 0 || wire.calls != 0 {
		t.Fatal("stale authority, incomplete owner state or a historical reference reached AWS")
	}

	wire.mode = "wrong-account"
	command(inspect, 1)
	wire.mode = "unknown-descendant"
	command(inspect, 1)
	wire.mode = "repeated-cursor"
	command(inspect, 1)
	wire.mode = "changed-second-read"
	command(inspect, 1)
	wire.mode = "archive-race"
	wire.afterList = func() { write(archivePath, []byte("changed while inside provider dispatch")) }
	command(inspect, 1)
	wire.afterList = nil
	write(archivePath, archive)
	if _, err := os.Lstat(resultPath); !os.IsNotExist(err) {
		t.Fatal("failed inspections produced a provenance document")
	}
	wire.mode = ""
	// Existing signed V1 provenance and plans still use the projection
	// that excluded the schedule; the new field must not alter their bytes.
	original := att
	original.Scope.OwnerEvidenceSHA256 = terminalPhotoJSONEvidenceSHA(review.Evidence.WithoutJobSchedule())
	sign(original)
	v1Path, v1PlanPath := filepath.Join(dir, "older-provenance"), filepath.Join(dir, "older-plan")
	f.env["LEGACY_PROVENANCE_OUTPUT_FILE"] = v1Path
	command(inspect, 3)
	var v1 legacyTerminalPhotoProvenance
	v1Body := read(v1Path, &v1)
	encodedV1, encodeErr := json.Marshal(v1)
	if encodeErr != nil || !bytes.Equal(v1Body, encodedV1) || v1.Evidence.Job == nil || v1.Evidence.Job.NextAttemptAt != nil ||
		v1.Scope != original.Scope || v1.Fence.Attestation != original {
		t.Fatal("existing signed provenance gained unauthenticated scheduling data")
	}
	f.env["LEGACY_PROVENANCE_OUTPUT_FILE"], f.env["LEGACY_PROVENANCE_INPUT_FILE"] = v1PlanPath, v1Path
	f.env["LEGACY_ERASURE_ROLE_ARN"] = "arn:aws:iam::123456789012:role/legacy-erasure"
	f.env["LEGACY_PHOTO_ERASURE_PLANNING_ENABLED"] = "true"
	if oldPlan := command("plan-legacy-terminal-photo-erasure", 3); oldPlan.InventorySHA256 != terminalPhotoDigest(v1Body) {
		t.Fatal("planning did not preserve the archived evidence digest")
	}
	delete(f.env, "LEGACY_PHOTO_ERASURE_PLANNING_ENABLED")
	delete(f.env, "LEGACY_ERASURE_ROLE_ARN")
	delete(f.env, "LEGACY_PROVENANCE_INPUT_FILE")
	f.env["LEGACY_PROVENANCE_OUTPUT_FILE"] = resultPath
	sign(att)
	first, retry := command(inspect, 3), command(inspect, 3)
	var result legacyTerminalPhotoProvenance
	body := read(resultPath, &result)
	if first != retry || first.InventorySHA256 != terminalPhotoDigest(body) || result.Scope != review.Scope ||
		result.Binding != binding || result.Fence.Attestation != att || len(result.Inventory.Versions) != 3 ||
		result.Inventory.Versions[0].VersionID != "null" || result.Inventory.Versions[2].Key != processed {
		t.Fatalf("provider inventory was not canonical or replay-safe: versions=%d", len(result.Inventory.Versions))
	}
	const planPhase = "plan-legacy-terminal-photo-erasure"
	planPath := filepath.Join(dir, "erasure-plan")
	f.env["LEGACY_PROVENANCE_OUTPUT_FILE"], f.env["LEGACY_PROVENANCE_INPUT_FILE"] = planPath, resultPath
	f.env["LEGACY_ERASURE_ROLE_ARN"] = "arn:aws:iam::123456789012:role/legacy-erasure"
	command(planPhase, 2)
	f.env["LEGACY_PHOTO_ERASURE_PLANNING_ENABLED"] = "true"
	baseLoads := loads
	f.env["LEGACY_ERASURE_ROLE_ARN"] = binding.ReaderRole
	command(planPhase, 1)
	if loads != baseLoads {
		t.Fatal("invalid erase role reached provider resolution")
	}
	f.env["LEGACY_ERASURE_ROLE_ARN"] = "arn:aws:iam::123456789012:role/legacy-erasure"
	changedInventory := result
	changedInventory.Inventory.Versions = slices.Clone(result.Inventory.Versions)
	changedInventory.Inventory.Versions[0].VersionID = "replaced-version"
	writeJSON(resultPath, changedInventory)
	command(planPhase, 1)
	write(resultPath, body)
	planned := command(planPhase, 3)
	var plan media.LegacyTerminalPhotoErasurePlan
	planBody := read(planPath, &plan)
	if planned.Status != "LEGACY_TERMINAL_ERASURE_PLAN_WRITTEN" || planned.ProofSHA256 != terminalPhotoDigest(planBody) ||
		planned.ProofSHA256 != plan.SHA256() || planned.InventorySHA256 != first.InventorySHA256 ||
		plan.PayloadVersions != 2 || plan.DeleteMarkers != 1 || command(planPhase, 3) != planned {
		t.Fatal("legacy planning did not produce stable independently reviewable evidence")
	}
	f.env["LEGACY_ERASURE_PLAN_FILE"] = planPath
	receipt, verification := exerciseLegacyTerminalPhotoErasure(t, ctx, f, result, plan, fencePath, signer)
	exerciseLegacyTerminalPhotoRestore(t, ctx, f, admin, *target, preJobName, earlierName, closedName, receipt, verification, result.Evidence)
	var state string
	var revision int
	if err := admin.QueryRow(ctx, "SELECT lifecycle_state,version FROM media.assets WHERE id=$1", asset).Scan(&state, &revision); err != nil ||
		state != "REJECTED" || revision != 3 {
		t.Fatal("read-only provenance changed owner state", err)
	}
}

type legacyPhotoFixtureWire struct {
	t                  *testing.T
	binding            media.LegacyPhotoStorageBinding
	root, processed    string
	modified           time.Time
	mode               string
	calls, inventories int
	afterList          func()
}

func (w *legacyPhotoFixtureWire) RoundTrip(r *http.Request) (*http.Response, error) {
	w.calls++
	fail := func(msg string) (*http.Response, error) {
		w.t.Error(msg)
		return nil, fmt.Errorf("%s", msg)
	}
	reply := func(body string) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	}
	b := w.binding
	if r.URL.Scheme != "https" || r.Context().Err() != nil {
		return fail("legacy client escaped the secure transport")
	}
	if r.URL.Host == "sts."+b.Region+".amazonaws.com" && r.Method == http.MethodPost {
		if r.ParseForm() != nil {
			return fail("cannot decode STS request")
		}
		switch r.Form.Get("Action") {
		case "AssumeRole":
			var policy struct {
				Statement []struct {
					Effect, Resource string
					Action           []string
					Condition        map[string]map[string]string
				}
			}
			if r.Form.Get("RoleArn") != b.ReaderRole || r.Form.Get("RoleSessionName") != "planext4u-legacy-photo-inspection" ||
				json.Unmarshal([]byte(r.Form.Get("Policy")), &policy) != nil || len(policy.Statement) != 2 {
				return fail("legacy STS session was not independently scoped")
			}
			scope := "arn:aws:s3:::" + b.Bucket
			meta, list := policy.Statement[0], policy.Statement[1]
			if meta.Effect != "Allow" || list.Effect != "Allow" || meta.Resource != scope || list.Resource != scope ||
				len(meta.Condition) != 0 || len(list.Condition) != 1 || len(list.Condition["StringEquals"]) != 1 ||
				list.Condition["StringEquals"]["s3:prefix"] != w.root ||
				!slices.Equal(meta.Action, []string{"s3:GetBucketLocation", "s3:GetBucketVersioning"}) ||
				!slices.Equal(list.Action, []string{"s3:ListBucketVersions"}) {
				return fail("legacy role can reach object bodies, other prefixes or mutations")
			}
			w.inventories = 0
			return reply("<AssumeRoleResponse><AssumeRoleResult><Credentials><AccessKeyId>LEGACY-READER</AccessKeyId><SecretAccessKey>fixture</SecretAccessKey><SessionToken>legacy-session</SessionToken><Expiration>" +
				time.Now().UTC().Add(time.Hour).Format(time.RFC3339) + "</Expiration></Credentials></AssumeRoleResult></AssumeRoleResponse>")
		case "GetCallerIdentity":
			account := b.AccountID
			if w.mode == "wrong-account" {
				account = "987654321098"
			}
			return reply("<GetCallerIdentityResponse><GetCallerIdentityResult><Account>" + account + "</Account><Arn>arn:aws:sts::" + account +
				":assumed-role/legacy-inspection/planext4u-legacy-photo-inspection</Arn></GetCallerIdentityResult></GetCallerIdentityResponse>")
		}
	}
	header := r.Header.Get("Authorization")
	if r.Method != http.MethodGet || r.URL.Host != b.Bucket+".s3."+b.Region+".amazonaws.com" ||
		r.URL.Path != "/" || r.Header.Get("X-Amz-Expected-Bucket-Owner") != b.AccountID || r.Header.Get("X-Amz-Security-Token") != "legacy-session" ||
		!strings.Contains(header, "Credential=LEGACY-READER/") || !strings.Contains(header, "x-amz-expected-bucket-owner") {
		return fail("legacy client made an unexpected or unscoped storage call")
	}
	query := r.URL.Query()
	switch {
	case query.Has("location"):
		return reply("<LocationConstraint>" + b.Region + "</LocationConstraint>")
	case query.Has("versioning"):
		return reply("<VersioningConfiguration><Status>Enabled</Status></VersioningConfiguration>")
	case query.Has("versions") && query.Get("prefix") == w.root:
		entry := func(tag, key, id string, latest bool) string {
			return fmt.Sprintf("<%s><Key>%s</Key><VersionId>%s</VersionId><IsLatest>%t</IsLatest><LastModified>%s</LastModified></%s>",
				tag, key, id, latest, w.modified.Format(time.RFC3339), tag)
		}
		if query.Get("key-marker") == "" || w.mode == "repeated-cursor" {
			w.inventories++
			if w.afterList != nil {
				w.afterList()
			}
			return reply("<ListVersionsResult><IsTruncated>true</IsTruncated><NextKeyMarker>" + w.root +
				"</NextKeyMarker><NextVersionIdMarker>null</NextVersionIdMarker>" +
				entry("DeleteMarker", w.root, "root-marker", true) + entry("Version", w.root, "null", false) + "</ListVersionsResult>")
		}
		if query.Get("key-marker") != w.root || query.Get("version-id-marker") != "null" {
			return fail("legacy client skipped or changed the exact continuation cursor")
		}
		latestKey := w.processed
		if w.mode == "unknown-descendant" {
			latestKey = w.root + "/unexpected"
		}
		version := "derived-version"
		if w.mode == "changed-second-read" && w.inventories >= 2 {
			version = "different-version"
		}
		return reply("<ListVersionsResult><IsTruncated>false</IsTruncated>" +
			entry("Version", latestKey, version, true) + entry("Version", w.root+"-unrelated", "nearby", true) +
			"</ListVersionsResult>")
	default:
		return fail("legacy reader dispatched an unexpected query")
	}
}
