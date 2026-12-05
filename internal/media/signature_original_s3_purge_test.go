package media

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

const (
	syntheticSignatureBaseKey   = "SYNTHETIC_BASE"
	syntheticSignatureWorkerKey = "SYNTHETIC_WORKER"
	syntheticSignatureBarrierID = "signature-barrier-version"
)

type signaturePurgeWire struct {
	base *signatureOriginalWireFixture
	cfg  S3SignatureOriginalConfig
	now  time.Time

	versions []ObjectVersionEntry
	current  string
	seal     string
	deletes  []string
	puts     int
	sts      []string
	neighbor bool

	wrongWorker        bool
	lockedBucket       bool
	heldVersion        string
	retainedVersion    string
	loseBarrierAck     bool
	loseDeleteAck      string
	addAfterBarrier    bool
	truncate           bool
	restoreRole        string
	recreatedBarrierID string
}

func (fixture *signaturePurgeWire) RoundTrip(request *http.Request) (*http.Response, error) {
	fixture.base.t.Helper()
	if request.URL.Host == "sts."+fixture.cfg.Binding.Region+".amazonaws.com" {
		return fixture.stsReply(request)
	}
	if fixture.restoreRole != "" && request.Method != http.MethodGet && request.Method != http.MethodHead {
		fixture.base.t.Fatal("restore verification attempted a provider mutation")
	}
	if !strings.Contains(request.Header.Get("Authorization"), "Credential="+syntheticSignatureWorkerKey+"/") ||
		request.Header.Get("X-Amz-Security-Token") != "synthetic-assumed-session" ||
		request.Header.Get("X-Amz-Expected-Bucket-Owner") != fixture.cfg.Binding.AccountID ||
		!strings.Contains(request.Header.Get("Authorization"), "x-amz-expected-bucket-owner") {
		fixture.base.t.Fatal("signature purge request omitted exact signed worker or expected owner")
	}
	q := request.URL.Query()
	if q.Has("versions") {
		if q.Get("prefix") != fixture.base.asset.ObjectKey || request.Method != http.MethodGet {
			fixture.base.t.Fatal("listing escaped exact bound key")
		}
		return fixture.list(request), nil
	}
	if q.Has("object-lock") {
		if !fixture.lockedBucket {
			return signaturePurgeError(request, http.StatusNotFound, "ObjectLockConfigurationNotFoundError"), nil
		}
		return signaturePurgeReply(request, http.StatusOK, "<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled></ObjectLockConfiguration>"), nil
	}
	if request.URL.Path != "/"+fixture.base.asset.ObjectKey {
		return fixture.base.RoundTrip(request)
	}
	version := q.Get("versionId")
	if q.Has("retention") {
		until := fixture.now.Add(-time.Hour)
		if version == fixture.retainedVersion {
			until = fixture.now.Add(time.Hour)
		}
		return signaturePurgeReply(request, http.StatusOK, "<Retention><Mode>COMPLIANCE</Mode><RetainUntilDate>"+until.Format(time.RFC3339)+"</RetainUntilDate></Retention>"), nil
	}
	if q.Has("legal-hold") {
		status := "OFF"
		if version == fixture.heldVersion {
			status = "ON"
		}
		return signaturePurgeReply(request, http.StatusOK, "<LegalHold><Status>"+status+"</Status></LegalHold>"), nil
	}
	switch request.Method {
	case http.MethodHead:
		return fixture.head(request, version), nil
	case http.MethodPut:
		return fixture.putBarrier(request)
	case http.MethodDelete:
		return fixture.delete(request, version)
	default:
		fixture.base.t.Fatal("unexpected payload-read or mutation request in signature purge")
		return nil, nil
	}
}

func (fixture *signaturePurgeWire) stsReply(request *http.Request) (*http.Response, error) {
	fixture.base.t.Helper()
	data, err := io.ReadAll(request.Body)
	if err != nil || request.URL.Scheme != "https" || request.Method != http.MethodPost {
		fixture.base.t.Fatal("invalid STS request", err)
	}
	values, err := url.ParseQuery(string(data))
	if err != nil {
		fixture.base.t.Fatal(err)
	}
	action := values.Get("Action")
	fixture.sts = append(fixture.sts, action)
	authorization := request.Header.Get("Authorization")
	account := fixture.cfg.Binding.AccountID
	role, session := fixture.cfg.WorkerRoleARN, signaturePurgeRoleSession
	if fixture.restoreRole != "" {
		role, session = fixture.restoreRole, signatureRestoreRoleSession
	}
	arn := "arn:aws:sts::" + account + ":assumed-role/" + role[strings.LastIndex(role, "/")+1:] + "/" + session
	if fixture.wrongWorker {
		arn = "arn:aws:sts::" + account + ":assumed-role/signature-upload/" + signaturePurgeRoleSession
	}
	var payload string
	switch action {
	case "AssumeRole":
		if values.Get("RoleArn") != role || values.Get("RoleSessionName") != session ||
			!strings.Contains(authorization, "Credential="+syntheticSignatureBaseKey+"/") {
			fixture.base.t.Fatal("unexpected role assumption")
		}
		payload = "<AssumeRoleResponse><AssumeRoleResult><AssumedRoleUser><Arn>" + arn + "</Arn><AssumedRoleId>synthetic-assumed-role</AssumedRoleId></AssumedRoleUser>" +
			"<Credentials><AccessKeyId>" + syntheticSignatureWorkerKey + "</AccessKeyId><SecretAccessKey>synthetic-worker-secret</SecretAccessKey>" +
			"<SessionToken>synthetic-assumed-session</SessionToken><Expiration>" + time.Now().Add(time.Hour).UTC().Format(time.RFC3339) + "</Expiration></Credentials>" +
			"</AssumeRoleResult></AssumeRoleResponse>"
	case "GetCallerIdentity":
		if !strings.Contains(authorization, "Credential="+syntheticSignatureWorkerKey+"/") {
			fixture.base.t.Fatal("identity check used bootstrap credentials")
		}
		payload = "<GetCallerIdentityResponse><GetCallerIdentityResult><Account>" + account + "</Account><Arn>" + arn +
			"</Arn><UserId>synthetic-assumed-role</UserId></GetCallerIdentityResult></GetCallerIdentityResponse>"
	default:
		fixture.base.t.Fatal("unexpected STS action")
	}
	return signaturePurgeReply(request, http.StatusOK, payload), nil
}

func signaturePurgeReply(request *http.Request, code int, payload string) *http.Response {
	return &http.Response{StatusCode: code, Header: make(http.Header), Request: request, Body: io.NopCloser(strings.NewReader(payload))}
}

func signaturePurgeError(request *http.Request, code int, providerCode string) *http.Response {
	return signaturePurgeReply(request, code, "<Error><Code>"+providerCode+"</Code></Error>")
}

func (fixture *signaturePurgeWire) head(request *http.Request, version string) *http.Response {
	if version == "" {
		version = fixture.current
	}
	for _, entry := range fixture.versions {
		if entry.VersionID != version || entry.DeleteMarker {
			continue
		}
		response := signaturePurgeReply(request, http.StatusOK, "")
		response.Header = fixture.base.head.Clone()
		response.Header.Set("X-Amz-Version-Id", version)
		response.Header.Set("ETag", `"anchored-etag"`)
		if version == syntheticSignatureBarrierID || version == fixture.recreatedBarrierID {
			response.Header.Set("Content-Type", barrierContentType)
			response.Header.Set("Content-Length", "0")
			response.Header.Set("X-Amz-Checksum-Sha256", signatureEmptySHA256)
			response.Header.Set("X-Amz-Meta-"+barrierMetadataKey, fixture.seal)
		}
		return response
	}
	return signaturePurgeError(request, http.StatusNotFound, "NoSuchKey")
}

func (fixture *signaturePurgeWire) list(request *http.Request) *http.Response {
	var doc strings.Builder
	if fixture.truncate {
		doc.WriteString("<ListVersionsResult><IsTruncated>true</IsTruncated>")
	} else {
		doc.WriteString("<ListVersionsResult><IsTruncated>false</IsTruncated>")
	}
	row := func(entry ObjectVersionEntry, key string) {
		kind := "Version"
		if entry.DeleteMarker {
			kind = "DeleteMarker"
		}
		fmt.Fprintf(&doc, "<%s><Key>%s</Key><VersionId>", kind, key)
		_ = xml.EscapeText(&doc, []byte(entry.VersionID))
		fmt.Fprintf(&doc, "</VersionId><LastModified>%s</LastModified></%s>", entry.LastModified.Format(time.RFC3339), kind)
	}
	for _, entry := range fixture.versions {
		row(entry, fixture.base.asset.ObjectKey)
	}
	if fixture.neighbor {
		row(ObjectVersionEntry{VersionID: "untouched-neighbor", LastModified: fixture.now}, fixture.base.asset.ObjectKey+"-neighbor")
	}
	doc.WriteString("</ListVersionsResult>")
	return signaturePurgeReply(request, http.StatusOK, doc.String())
}

func (fixture *signaturePurgeWire) putBarrier(request *http.Request) (*http.Response, error) {
	var payload []byte
	if request.Body != nil {
		payload, _ = io.ReadAll(request.Body)
	}
	seal := request.Header.Get("X-Amz-Meta-" + barrierMetadataKey)
	if fixture.current != fixture.base.head.Get("X-Amz-Version-Id") || request.Header.Get("If-Match") != `"anchored-etag"` ||
		request.URL.Query().Has("versionId") || len(payload) != 0 || request.ContentLength != 0 ||
		request.Header.Get("X-Amz-Checksum-Sha256") != signatureEmptySHA256 || !validSignaturePurgeDigest(seal) {
		fixture.base.t.Fatal("provider barrier escaped exact conditional empty write")
	}
	fixture.puts++
	fixture.seal = seal
	fixture.current = syntheticSignatureBarrierID
	fixture.versions = append([]ObjectVersionEntry{{VersionID: syntheticSignatureBarrierID, LastModified: fixture.now}}, fixture.versions...)
	if fixture.addAfterBarrier {
		fixture.versions = append(fixture.versions, ObjectVersionEntry{VersionID: "unreviewed-late-version", LastModified: fixture.now})
	}
	if fixture.loseBarrierAck {
		fixture.loseBarrierAck = false
		return nil, errors.New("synthetic lost provider acknowledgement")
	}
	response := signaturePurgeReply(request, http.StatusOK, "")
	response.Header.Set("X-Amz-Version-Id", syntheticSignatureBarrierID)
	return response, nil
}

func (fixture *signaturePurgeWire) delete(request *http.Request, version string) (*http.Response, error) {
	if version == "" || version == fixture.current || fixture.current != syntheticSignatureBarrierID ||
		request.Header.Get("X-Amz-Bypass-Governance-Retention") != "" {
		fixture.base.t.Fatal("attempt to delete current barrier, an unbound version, or bypass retention")
	}
	for i, entry := range fixture.versions {
		if entry.VersionID != version {
			continue
		}
		fixture.versions = append(fixture.versions[:i], fixture.versions[i+1:]...)
		fixture.deletes = append(fixture.deletes, version)
		if fixture.loseDeleteAck == version {
			fixture.loseDeleteAck = ""
			return nil, errors.New("synthetic lost delete acknowledgement")
		}
		response := signaturePurgeReply(request, http.StatusNoContent, "")
		response.Header.Set("X-Amz-Version-Id", version)
		response.Header.Set("X-Amz-Delete-Marker", strconv.FormatBool(entry.DeleteMarker))
		return response, nil
	}
	fixture.base.t.Fatal("attempt to delete version absent from authenticated fixture")
	return nil, nil
}

func signaturePurgeFixture(t *testing.T) (*signaturePurgeWire, *mediaerasurejournal.Directory, mediaerasurejournal.PendingReceipt) {
	t.Helper()
	base, cfg, _ := signatureOriginalFixture(t)
	now := time.Now().UTC().Truncate(time.Second)
	ready := now.Add(-8 * time.Hour)
	base.asset.State = StateDeleted
	base.asset.Version = 4
	base.asset.CreatedAt = ready.Add(-time.Minute)
	base.asset.ReadyAt = &ready
	base.asset.UploadExpiresAt = ready.Add(time.Minute)
	anchorVersion := base.head.Get("X-Amz-Version-Id")
	fixture := &signaturePurgeWire{base: base, cfg: cfg, now: now, current: anchorVersion,
		versions: []ObjectVersionEntry{{VersionID: anchorVersion, LastModified: ready},
			{VersionID: "older-data", LastModified: ready.Add(-time.Minute)}, {VersionID: "older-marker", DeleteMarker: true, LastModified: ready.Add(-time.Minute)}},
	}
	path := t.TempDir()
	if err := os.Chmod(path, 0o700); err != nil {
		t.Fatal(err)
	}
	id, key := uuid.NewString(), []byte(strings.Repeat("k", 32))
	if err := mediaerasurejournal.ProvisionDirectory(t.Context(), path, id, key); err != nil {
		t.Fatal(err)
	}
	journal, err := mediaerasurejournal.OpenDirectory(t.Context(), path, id, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = journal.Close() })
	sha, _ := cfg.Binding.Fingerprint()
	change := "change-" + strings.Repeat("a", 64)
	pending, err := journal.AppendPending(t.Context(), mediaerasurejournal.Pending{
		Anchor: mediaerasurejournal.Anchor{
			Scope: mediaerasurejournal.Scope{TenantID: base.asset.TenantID, Country: base.asset.Country, SubjectID: base.asset.OwnerID,
				AssetID: base.asset.ID, NamespaceID: cfg.Binding.GenerationID.String()},
			Cohort: mediaerasurejournal.CohortUnusedDeliverySignature, ResourceID: base.asset.ResourceID, OriginalChangeID: change,
			RetainedRevision: 3, TombstoneRevision: 4, NamespaceSHA256: sha, ProviderVersionID: anchorVersion, ProviderSHA256: base.asset.SHA256,
			LastRetainedAt: ready, UploadExpiresAt: base.asset.UploadExpiresAt,
		},
		ApprovalChangeID: change, PolicyRevision: 1, EvidenceID: uuid.NewString(), CatalogSHA256: strings.Repeat("e", 64),
		AuthorizedAt: now, CutoffAt: now.Add(-time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	return fixture, journal, pending
}

func (fixture *signaturePurgeWire) newPurger(t *testing.T, journal SignatureOriginalPurgeJournal) (*S3SignatureOriginalPurger, error) {
	t.Helper()
	return NewS3SignatureOriginalPurger(t.Context(), aws.Config{Region: fixture.cfg.Binding.Region,
		Credentials: credentials.NewStaticCredentialsProvider(syntheticSignatureBaseKey, "synthetic-bootstrap-secret", ""),
		HTTPClient:  &http.Client{Transport: fixture}}, fixture.cfg, []byte(strings.Repeat("s", 32)), journal,
		func() time.Time { return fixture.now })
}

func TestS3SignatureOriginalPurgeUsesWorkerAndKeepsAuthenticatedBarrier(t *testing.T) {
	fixture, journal, pending := signaturePurgeFixture(t)
	fixture.neighbor = true
	purger, err := fixture.newPurger(t, journal)
	if err != nil || strings.Join(fixture.sts, ",") != "AssumeRole,GetCallerIdentity" {
		t.Fatal("exact worker identity could not start", err)
	}
	lookup := pending.Pending.Lookup()
	proof, err := purger.PurgeSignatureOriginal(t.Context(), fixture.base.asset, lookup, pending.SHA256, fixture.now)
	if err != nil || !validSignaturePurgeDigest(proof) || fixture.puts != 1 || len(fixture.versions) != 1 || fixture.current != syntheticSignatureBarrierID ||
		strings.Join(fixture.deletes, ",") != "older-data,"+pending.Pending.Anchor.ProviderVersionID+",older-marker" {
		t.Fatal("exact original, historical data, and marker purge did not finish with a retained barrier", err)
	}
	if _, err := journal.AppendVerified(t.Context(), mediaerasurejournal.Verified{Lookup: lookup, PendingSHA256: pending.SHA256,
		ObservedAt: fixture.now, ProofSHA256: proof}); err != nil {
		t.Fatal(err)
	}
	if got, err := purger.PurgeSignatureOriginal(t.Context(), fixture.base.asset, lookup, pending.SHA256, fixture.now); err != nil || got != proof || fixture.puts != 1 || len(fixture.deletes) != 3 {
		t.Fatal("verified retry changed the original observation or provider state", err)
	}
	fixture.versions = append(fixture.versions, ObjectVersionEntry{VersionID: "restored-old-version", LastModified: fixture.now.Add(-9 * time.Hour)})
	if got, err := purger.PurgeSignatureOriginal(t.Context(), fixture.base.asset, lookup, pending.SHA256, fixture.now); !errors.Is(err, ErrVersionPurgeBlocked) || got != "" || len(fixture.deletes) != 3 {
		t.Fatal("verified retry silently discarded restored data", err)
	}
}

func TestS3SignatureOriginalPurgeRecoversMissingAnchorOnlyWithDurableAttempt(t *testing.T) {
	fixture, journal, pending := signaturePurgeFixture(t)
	fixture.loseBarrierAck = true
	fixture.loseDeleteAck = pending.Pending.Anchor.ProviderVersionID
	purger, err := fixture.newPurger(t, journal)
	if err != nil {
		t.Fatal(err)
	}
	asset, lookup := fixture.base.asset, pending.Pending.Lookup()
	if got, err := purger.PurgeSignatureOriginal(t.Context(), asset, lookup, pending.SHA256, fixture.now); !errors.Is(err, ErrDependency) || got != "" || fixture.puts != 1 || len(fixture.deletes) != 0 {
		t.Fatal("lost barrier acknowledgement advanced deletion", err)
	}
	if got, err := purger.PurgeSignatureOriginal(t.Context(), asset, lookup, pending.SHA256, fixture.now); !errors.Is(err, ErrDependency) || got != "" || len(fixture.deletes) != 2 {
		t.Fatal("lost delete acknowledgement did not leave resumable marker state", err)
	}
	next := pending.Pending
	next.ApprovalChangeID, next.PolicyRevision = "change-"+strings.Repeat("b", 64), 2
	if got, err := purger.PurgeSignatureOriginal(t.Context(), asset, next.Lookup(), pending.SHA256, fixture.now); !errors.Is(err, ErrDependency) || got != "" || len(fixture.deletes) != 2 {
		t.Fatal("missing durable approval advanced a resumed purge", err)
	}
	reapproval, err := journal.AppendPending(t.Context(), next)
	if err != nil {
		t.Fatal(err)
	}
	got, err := purger.PurgeSignatureOriginal(t.Context(), asset, reapproval.Pending.Lookup(), reapproval.SHA256, fixture.now)
	if err != nil || !validSignaturePurgeDigest(got) || fixture.puts != 1 || len(fixture.deletes) != 3 || len(fixture.versions) != 1 ||
		fixture.versions[0].VersionID != syntheticSignatureBarrierID {
		t.Fatal("independent exact reapproval failed to resume the same barrier", err)
	}
}

func TestS3SignatureOriginalPurgeFailsClosedBeforeVersionDeletion(t *testing.T) {
	for _, scenario := range []struct {
		name   string
		change func(*signaturePurgeWire, *mediaerasurejournal.PendingReceipt)
		want   error
		puts   int
	}{
		{"empty-without-barrier", func(f *signaturePurgeWire, _ *mediaerasurejournal.PendingReceipt) { f.versions, f.current = nil, "" }, ErrVersionPurgeBlocked, 0},
		{"different-current-version", func(f *signaturePurgeWire, _ *mediaerasurejournal.PendingReceipt) { f.current = "older-data" }, ErrVersionPurgeBlocked, 0},
		{"missing-provider-checksum", func(f *signaturePurgeWire, _ *mediaerasurejournal.PendingReceipt) {
			f.base.head.Del("X-Amz-Checksum-Sha256")
			f.base.head.Set("X-Amz-Meta-Sha256", f.base.asset.SHA256)
		}, ErrVersionPurgeBlocked, 0},
		{"foreign-barrier", func(f *signaturePurgeWire, _ *mediaerasurejournal.PendingReceipt) {
			f.current, f.seal = syntheticSignatureBarrierID, strings.Repeat("f", 64)
			f.versions = []ObjectVersionEntry{{VersionID: syntheticSignatureBarrierID, LastModified: f.now}}
		}, ErrVersionPurgeBlocked, 0},
		{"young-data", func(f *signaturePurgeWire, _ *mediaerasurejournal.PendingReceipt) { f.versions[1].LastModified = f.now }, ErrVersionPurgeBlocked, 0},
		{"young-marker", func(f *signaturePurgeWire, _ *mediaerasurejournal.PendingReceipt) { f.versions[2].LastModified = f.now }, ErrVersionPurgeBlocked, 0},
		{"legal-hold", func(f *signaturePurgeWire, _ *mediaerasurejournal.PendingReceipt) {
			f.lockedBucket, f.heldVersion = true, "older-data"
		}, ErrVersionPurgeBlocked, 0},
		{"provider-retention", func(f *signaturePurgeWire, p *mediaerasurejournal.PendingReceipt) {
			f.lockedBucket, f.retainedVersion = true, p.Pending.Anchor.ProviderVersionID
		}, ErrVersionPurgeBlocked, 0},
		{"truncated-listing", func(f *signaturePurgeWire, _ *mediaerasurejournal.PendingReceipt) { f.truncate = true }, ErrDependency, 0},
		{"wrong-pending-digest", func(_ *signaturePurgeWire, p *mediaerasurejournal.PendingReceipt) { p.SHA256 = strings.Repeat("f", 64) }, ErrVersionPurgeBlocked, 0},
		{"new-version-after-barrier", func(f *signaturePurgeWire, _ *mediaerasurejournal.PendingReceipt) { f.addAfterBarrier = true }, ErrDependency, 1},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			fixture, journal, pending := signaturePurgeFixture(t)
			scenario.change(fixture, &pending)
			purger, err := fixture.newPurger(t, journal)
			if err != nil {
				t.Fatal(err)
			}
			got, err := purger.PurgeSignatureOriginal(t.Context(), fixture.base.asset, pending.Pending.Lookup(), pending.SHA256, fixture.now)
			if !errors.Is(err, scenario.want) || got != "" || len(fixture.deletes) != 0 || fixture.puts != scenario.puts {
				t.Fatal("blocked purge advanced past its safe provider boundary", err)
			}
		})
	}
	t.Run("fresh-cutoff-cannot-widen-journal", func(t *testing.T) {
		fixture, journal, pending := signaturePurgeFixture(t)
		fixture.versions[1].LastModified = fixture.now.Add(-30 * time.Minute)
		purger, err := fixture.newPurger(t, journal)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := purger.PurgeSignatureOriginal(t.Context(), fixture.base.asset, pending.Pending.Lookup(), pending.SHA256, fixture.now); !errors.Is(err, ErrVersionPurgeBlocked) || got != "" || fixture.puts != 0 {
			t.Fatal("fresh cutoff widened the durable cutoff", err)
		}
	})
	t.Run("journal-cutoff-cannot-widen-fresh", func(t *testing.T) {
		fixture, journal, pending := signaturePurgeFixture(t)
		fixture.versions[1].LastModified = fixture.now.Add(-2 * time.Hour)
		purger, err := fixture.newPurger(t, journal)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := purger.PurgeSignatureOriginal(t.Context(), fixture.base.asset, pending.Pending.Lookup(), pending.SHA256, fixture.now.Add(-3*time.Hour)); !errors.Is(err, ErrVersionPurgeBlocked) || got != "" || fixture.puts != 0 {
			t.Fatal("durable cutoff widened the current cutoff", err)
		}
	})
	fixture, journal, _ := signaturePurgeFixture(t)
	fixture.wrongWorker = true
	if purger, err := fixture.newPurger(t, journal); !errors.Is(err, ErrPrivateUploadWriteFenceRequired) || purger != nil || fixture.base.requests != 0 {
		t.Fatal("wrong assumed identity reached the signature bucket", err)
	}
}
