//go:build integration && (linux || darwin)

package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
	"github.com/yazhsab/planext4u-backend/internal/mediawriterfence"
)

func exerciseLegacyTerminalPhotoErasure(t *testing.T, ctx context.Context, f photoSourceFixture, inspected legacyTerminalPhotoProvenance,
	plan media.LegacyTerminalPhotoErasurePlan, fencePath string, issuer ed25519.PrivateKey) (terminalPhotoErasureReceipt, mediaerasurejournal.TerminalPhotoErasureVerification) {
	t.Helper()
	const reserve, erase, verify = "reserve-legacy-terminal-photo-erasure", "erase-legacy-terminal-photo", "verify-legacy-terminal-photo-erasure"
	reviewer := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{28}, ed25519.SeedSize))
	dir := filepath.Dir(fencePath)
	reviewKeyPath, reviewPath := filepath.Join(dir, "eraser-reviewer-public"), filepath.Join(dir, "eraser-review")
	seedPath := filepath.Join(dir, "eraser-checkpoint-seed")
	receiptPath := filepath.Join(dir, "terminal-receipt")
	write := func(path string, body []byte) {
		t.Helper()
		if err := os.WriteFile(path, body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	encode := func(value any) []byte {
		t.Helper()
		body, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return body
	}
	f.env["LEGACY_ERASURE_APPROVAL_PUBLIC_KEY_FILE"], f.env["LEGACY_ERASURE_APPROVAL_FILE"] = reviewKeyPath, reviewPath
	write(reviewKeyPath, reviewer.Public().(ed25519.PublicKey))
	write(seedPath, bytes.Repeat([]byte{7}, ed25519.SeedSize))
	originalFence := encode(inspected.Fence)
	at := inspected.Fence.Attestation.IssuedAt
	expiry := at.Add(40 * time.Second)
	approval := mediawriterfence.LegacyTerminalPhotoErasureApproval{
		ApprovalID: uuid.NewString(), PlanSHA256: plan.SHA256(), WriterFenceSHA256: terminalPhotoDigest(originalFence),
		IssuedAt: at, ExpiresAt: expiry,
	}
	writeApproval := func(a mediawriterfence.LegacyTerminalPhotoErasureApproval, signer ed25519.PrivateKey) {
		t.Helper()
		message, err := a.SigningBytes()
		if err != nil {
			t.Fatal(err)
		}
		write(reviewPath, encode(mediawriterfence.LegacyTerminalPhotoErasureEnvelope{
			Approval: a, Signature: hex.EncodeToString(ed25519.Sign(signer, message)),
		}))
	}
	writeFence := func(fence mediawriterfence.LegacyTerminalPhotoAttestation) string {
		t.Helper()
		message, err := fence.SigningBytes()
		if err != nil {
			t.Fatal(err)
		}
		body := encode(mediawriterfence.LegacyTerminalPhotoEnvelope{
			Attestation: fence, Signature: hex.EncodeToString(ed25519.Sign(issuer, message)),
		})
		write(fencePath, body)
		return terminalPhotoDigest(body)
	}
	writeApproval(approval, reviewer)
	root, child, err := inspected.Evidence.ObjectKeys()
	if err != nil {
		t.Fatal(err)
	}
	wire := &legacyErasureFixtureWire{
		binding: inspected.Binding, writerRole: plan.RecoveryRoleARN, root: root, child: child,
		versions: slices.Clone(inspected.Inventory.Versions), sessions: make(map[string]legacyErasureFixturePolicy),
	}
	base := aws.Config{Region: inspected.Binding.Region, Credentials: credentials.NewStaticCredentialsProvider("FIXTURE", "fixture-only", ""),
		HTTPClient: &http.Client{Transport: wire}}
	loads := 0
	loadAWS := func(_ context.Context, region string) (aws.Config, error) {
		loads++
		if region != base.Region {
			t.Fatal("legacy command loaded credentials in a different region")
		}
		return base, nil
	}
	clock := func() time.Time { return at.Add(time.Second) }
	call := func(phase string, want int) originalRecoveryResult {
		t.Helper()
		var out, diagnostic bytes.Buffer
		if got := runLegacyTerminalErasureOperation(ctx, phase, func(key string) string { return f.env[key] }, &out, &diagnostic, loadAWS, clock); got != want {
			t.Fatalf("%s returned %d, want %d (%s)", phase, got, want, diagnostic.String())
		}
		var result originalRecoveryResult
		if (want == 3 && (json.Unmarshal(out.Bytes(), &result) != nil || diagnostic.Len() != 0)) ||
			(want != 3 && out.Len() != 0) ||
			strings.Contains(out.String()+diagnostic.String(), root) || strings.Contains(out.String()+diagnostic.String(), inspected.Evidence.OwnerID) {
			t.Fatal("legacy command emitted inconsistent or private output")
		}
		return result
	}
	call(reserve, 2)
	f.env["LEGACY_TERMINAL_ERASURE_EXECUTION_ENABLED"] = "true"
	f.env["TERMINAL_ERASURE_RECEIPT_FILE"] = receiptPath
	call(erase, 1)
	call(verify, 2)
	f.env["RECOVERY_SIGNING_SEED_FILE"] = seedPath
	call(erase, 2)
	delete(f.env, "TERMINAL_ERASURE_RECEIPT_FILE")

	write(reviewKeyPath, issuer.Public().(ed25519.PublicKey))
	writeApproval(approval, issuer)
	call(reserve, 1)
	write(reviewKeyPath, reviewer.Public().(ed25519.PublicKey))
	wrong := approval
	wrong.PlanSHA256 = strings.Repeat("b", 64)
	writeApproval(wrong, reviewer)
	call(reserve, 1)
	writeApproval(approval, reviewer)
	archivePath := f.env["LEGACY_STORAGE_ARCHIVE_FILE"]
	archive, err := os.ReadFile(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	write(archivePath, []byte("changed archive"))
	call(reserve, 1)
	write(archivePath, archive)
	fence := inspected.Fence.Attestation
	fence.IssuedAt = fence.IssuedAt.Add(time.Nanosecond)
	firstRenewal := approval
	firstRenewal.IssuedAt, firstRenewal.WriterFenceSHA256 = fence.IssuedAt, writeFence(fence)
	writeApproval(firstRenewal, reviewer)
	call(reserve, 1)
	write(fencePath, originalFence)
	writeApproval(approval, reviewer)
	reserved := call(reserve, 3)
	if reserved.Status != "LEGACY_TERMINAL_ERASURE_RESERVED" || reserved.ProofSHA256 != plan.SHA256() || reserved != call(reserve, 3) ||
		loads != 0 || wire.calls != 0 {
		t.Fatal("legacy reservation did not durably repeat its redacted result without provider access")
	}

	// The live fence may be renewed after reservation. The original
	// provenance, approval keys, plan and protected intent still bind it.
	delete(f.env, "RECOVERY_SIGNING_SEED_FILE")
	f.env["TERMINAL_ERASURE_RECEIPT_FILE"] = receiptPath
	write(receiptPath, []byte("unexpected receipt"))
	call(erase, 1)
	if loads != 0 {
		t.Fatal("unexpected receipt reached provider initialization")
	}
	if err := os.Remove(receiptPath); err != nil {
		t.Fatal(err)
	}
	wire.afterList = func() { write(archivePath, []byte("changed during inspection")) }
	call(erase, 1)
	wire.afterList = nil
	write(archivePath, archive)
	wire.activeRetention = true
	call(erase, 1)
	wire.activeRetention = false
	wire.legalHold = true
	call(erase, 1)
	wire.legalHold = false
	wire.versions = slices.Delete(slices.Clone(inspected.Inventory.Versions), 2, 3)
	call(erase, 1)
	wire.versions = append(slices.Clone(inspected.Inventory.Versions), media.LegacyPhotoVersion{
		Key: root + "/unknown", VersionID: "unexpected", Latest: true, LastModified: inspected.Inventory.Versions[0].LastModified,
	})
	call(erase, 1)
	if len(wire.deletes) != 0 || wire.writerSessions != 0 {
		t.Fatal("a protected or inconsistent inventory acquired mutation authority")
	}
	wire.versions = slices.Clone(inspected.Inventory.Versions)
	wire.dropDeleteResponse = true
	call(erase, 1)
	if !slices.Equal(wire.deletes, []string{"null"}) {
		t.Fatal("first invocation did not stop after the ambiguous delete")
	}
	if _, err := os.Lstat(receiptPath); !os.IsNotExist(err) {
		t.Fatal("incomplete deletion published a receipt")
	}
	afterExpiry := expiry.Add(time.Second)
	clock = func() time.Time { return afterExpiry }
	oldLoads := loads
	call(erase, 1)
	if loads != oldLoads {
		t.Fatal("expired approval reached the provider")
	}
	fence = inspected.Fence.Attestation
	fence.CoverageThrough, fence.IssuedAt, fence.ExpiresAt = afterExpiry, afterExpiry, afterExpiry.Add(3*time.Minute)
	approval.IssuedAt, approval.ExpiresAt = afterExpiry, fence.ExpiresAt
	approval.WriterFenceSHA256 = writeFence(fence)
	substitute := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{29}, ed25519.SeedSize))
	write(reviewKeyPath, substitute.Public().(ed25519.PublicKey))
	writeApproval(approval, substitute)
	call(erase, 1)
	if loads != oldLoads {
		t.Fatal("a renewed review could change the protected review authority")
	}
	write(reviewKeyPath, reviewer.Public().(ed25519.PublicKey))
	writeApproval(approval, reviewer)
	completed := call(erase, 3)
	if completed.Status != "LEGACY_TERMINAL_VERSIONS_ERASED_RESTORE_FENCED" || completed != call(erase, 3) ||
		!slices.Equal(wire.deletes, []string{"null", "derived-version", "root-marker"}) || len(wire.versions) != 0 {
		t.Fatal("legacy command did not recover and verify only the remaining ordered versions")
	}

	f.env["LEGACY_TERMINAL_ERASURE_VERIFICATION_ENABLED"] = "true"
	f.env["RECOVERY_SIGNING_SEED_FILE"] = seedPath
	var receipt terminalPhotoErasureReceipt
	receiptInput, err := readTerminalRestoreInput(receiptPath, &receipt)
	if err != nil || receipt.Format != legacyTerminalPhotoReceiptFormat || receipt.ProofSHA256 != completed.ProofSHA256 {
		t.Fatal("completed invocation did not produce the exact private receipt", err)
	}
	wire.versions = slices.Clone(inspected.Inventory.Versions[:1])
	wire.versions[0].Latest = true
	call(verify, 1)
	wire.versions = nil
	beforeVerification := wire.writerSessions
	result := call(verify, 3)
	if result.Status != "LEGACY_TERMINAL_ERASURE_VERIFIED_RESTORE_FENCED" || result != call(verify, 3) ||
		wire.writerSessions != beforeVerification || len(wire.deletes) != 3 {
		t.Fatal("legacy verification did not preserve its first observation under read-only authority")
	}
	delete(f.env, "RECOVERY_SIGNING_SEED_FILE")
	oldLoads = loads
	call(erase, 1)
	if loads != oldLoads || receiptInput.check() != nil {
		t.Fatal("verified legacy plan reused its mutation authority or changed its receipt")
	}
	source, err := openPhotoPinnedSource(ctx, f.config)
	if err != nil {
		t.Fatal(err)
	}
	defer source.close()
	if _, err := source.store.PinnedLatest(ctx, source.pin); err == nil {
		t.Fatal("ordinary restore was admitted before receipt reconciliation and adoption")
	}
	verified, err := source.store.ReadTerminalPhotoErasureVerification(ctx, receipt.Intent)
	if err != nil || verified.SHA256() != result.ProofSHA256 {
		t.Fatal("operator verification did not leave the exact signed observation", err)
	}
	t.Log("legacy operator gated provider access, recovered a lost delete with renewed review, and sealed read-only verification")
	return receipt, verified
}

type legacyErasureFixturePolicy struct {
	role, session, key, version string
}

type legacyErasureFixtureWire struct {
	binding                                        media.LegacyPhotoStorageBinding
	writerRole, root, child                        string
	versions                                       []media.LegacyPhotoVersion
	deletes                                        []string
	sessions                                       map[string]legacyErasureFixturePolicy
	calls, writerSessions                          int
	activeRetention, legalHold, dropDeleteResponse bool
	afterList                                      func()
}

func (w *legacyErasureFixtureWire) RoundTrip(r *http.Request) (*http.Response, error) {
	w.calls++
	b := w.binding
	response := func(body string) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	}
	header := r.Header.Get("Authorization")
	_, key, _ := strings.Cut(header, "Credential=")
	key, _, _ = strings.Cut(key, "/")
	session := w.sessions[key]
	if r.URL.Scheme != "https" || r.Context().Err() != nil {
		return nil, errors.New("insecure legacy fixture dispatch")
	}
	if r.URL.Host == "sts."+b.Region+".amazonaws.com" && r.Method == http.MethodPost && r.ParseForm() == nil {
		switch r.Form.Get("Action") {
		case "AssumeRole":
			policy, err := w.assume(r)
			if err != nil {
				return nil, err
			}
			key = fmt.Sprintf("LEGACY-FIXTURE-%d", len(w.sessions)+1)
			w.sessions[key] = policy
			expiry := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
			return response("<AssumeRoleResponse><AssumeRoleResult><Credentials><AccessKeyId>" + key +
				"</AccessKeyId><SecretAccessKey>fixture</SecretAccessKey><SessionToken>fixture-session</SessionToken><Expiration>" +
				expiry + "</Expiration></Credentials></AssumeRoleResult></AssumeRoleResponse>")
		case "GetCallerIdentity":
			if session.role == "" {
				return nil, errors.New("unscoped fixture identity call")
			}
			role := session.role[strings.LastIndex(session.role, "/")+1:]
			return response("<GetCallerIdentityResponse><GetCallerIdentityResult><Account>" + b.AccountID + "</Account><Arn>arn:aws:sts::" +
				b.AccountID + ":assumed-role/" + role + "/" + session.session + "</Arn></GetCallerIdentityResult></GetCallerIdentityResponse>")
		}
	}
	if r.URL.Host != b.Bucket+".s3."+b.Region+".amazonaws.com" || r.Header.Get("X-Amz-Expected-Bucket-Owner") != b.AccountID ||
		!strings.Contains(header, "x-amz-expected-bucket-owner") {
		return nil, errors.New("legacy fixture call lost exact expected owner")
	}
	q := r.URL.Query()
	object := strings.TrimPrefix(r.URL.Path, "/")
	switch session.session {
	case "planext4u-legacy-photo-inspection":
		if r.Method == http.MethodGet && object == "" {
			switch {
			case q.Has("location"):
				return response("<LocationConstraint>" + b.Region + "</LocationConstraint>")
			case q.Has("versioning"):
				return response("<VersioningConfiguration><Status>Enabled</Status></VersioningConfiguration>")
			case q.Has("versions") && q.Get("prefix") == w.root:
				var body strings.Builder
				body.WriteString("<ListVersionsResult><IsTruncated>false</IsTruncated>")
				for _, v := range w.versions {
					tag := "Version"
					if v.DeleteMarker {
						tag = "DeleteMarker"
					}
					fmt.Fprintf(&body, "<%s><Key>%s</Key><VersionId>%s</VersionId><IsLatest>%t</IsLatest><LastModified>%s</LastModified></%s>",
						tag, v.Key, v.VersionID, v.Latest, v.LastModified.Format(time.RFC3339), tag)
				}
				body.WriteString("</ListVersionsResult>")
				if w.afterList != nil {
					w.afterList()
				}
				return response(body.String())
			}
		}
	case "planext4u-legacy-photo-retention":
		if r.Method == http.MethodGet {
			if object == "" && q.Has("object-lock") {
				return response("<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled></ObjectLockConfiguration>")
			}
			if object == w.root || object == w.child {
				if q.Has("retention") && q.Get("versionId") != "" {
					until := time.Now().UTC().Add(-time.Hour)
					if w.activeRetention && object == w.child {
						until = until.Add(2 * time.Hour)
					}
					return response("<Retention><Mode>COMPLIANCE</Mode><RetainUntilDate>" +
						until.Format(time.RFC3339) + "</RetainUntilDate></Retention>")
				}
				if q.Has("legal-hold") && q.Get("versionId") != "" {
					hold := "OFF"
					if w.legalHold && object == w.child {
						hold = "ON"
					}
					return response("<LegalHold><Status>" + hold + "</Status></LegalHold>")
				}
			}
		}
	case "planext4u-legacy-photo-delete":
		if r.Method == http.MethodDelete && object == session.key && q.Get("versionId") == session.version &&
			len(q) == 2 && q.Get("x-id") == "DeleteObject" && r.Header.Get("X-Amz-Bypass-Governance-Retention") == "" {
			for index, v := range w.versions {
				if v.Key != object || v.VersionID != session.version {
					continue
				}
				w.deletes = append(w.deletes, v.VersionID)
				w.versions = slices.Delete(w.versions, index, index+1)
				if w.dropDeleteResponse {
					w.dropDeleteResponse = false
					return nil, io.ErrUnexpectedEOF
				}
				reply, _ := response("")
				reply.StatusCode = http.StatusNoContent
				reply.Header.Set("X-Amz-Version-Id", v.VersionID)
				reply.Header.Set("X-Amz-Delete-Marker", fmt.Sprint(v.DeleteMarker))
				return reply, nil
			}
		}
	}
	return nil, errors.New("unexpected provider operation in the synthetic legacy account")
}

func (w *legacyErasureFixtureWire) assume(r *http.Request) (legacyErasureFixturePolicy, error) {
	policy := legacyErasureFixturePolicy{role: r.Form.Get("RoleArn"), session: r.Form.Get("RoleSessionName")}
	bucket := "arn:aws:s3:::" + w.binding.Bucket
	switch policy.session {
	case "planext4u-legacy-photo-inspection", "planext4u-legacy-photo-retention":
		if policy.role == w.binding.ReaderRole {
			return policy, nil
		}
	case "planext4u-legacy-photo-delete":
		var decoded struct {
			Statement []struct {
				Effect, Action, Resource string
				Condition                map[string]map[string]string
			}
		}
		if policy.role == w.writerRole && json.Unmarshal([]byte(r.Form.Get("Policy")), &decoded) == nil && len(decoded.Statement) == 1 {
			s := decoded.Statement[0]
			policy.key, policy.version = strings.TrimPrefix(s.Resource, bucket+"/"), s.Condition["StringEquals"]["s3:VersionId"]
			if s.Effect == "Allow" && s.Action == "s3:DeleteObjectVersion" && (policy.key == w.root || policy.key == w.child) &&
				len(s.Condition) == 1 && len(s.Condition["StringEquals"]) == 1 && policy.version != "" {
				w.writerSessions++
				return policy, nil
			}
		}
	}
	return legacyErasureFixturePolicy{}, errors.New("unscoped synthetic role request")
}
