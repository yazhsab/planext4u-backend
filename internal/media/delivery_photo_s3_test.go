package media

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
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

const photoTestDescriptor = "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"

type photoWireBucket struct {
	kind, key, current, seal, anchorVersion string
	head                                    http.Header
	versions                                []ObjectVersionEntry
	extra                                   string
	badConfig                               string
	hold, retained, young, losePut          bool
	loseDelete                              string
	truncate, missingTruncation             bool
	lateVersion                             bool
}

type photoS3Wire struct {
	t                    *testing.T
	binding              DeliveryPhotoStorageBinding
	asset                Asset
	now                  time.Time
	buckets              map[string]*photoWireBucket
	policies             map[string][]byte
	journal              *mediaerasurejournal.Directory
	pending              mediaerasurejournal.PendingReceipt
	checkpoint           *mediaerasurejournal.CheckpointStore
	authority            *mediaerasurejournal.ProtectionAuthority
	readRole             string
	wrongRole            bool
	requiredPendingCount int
	puts                 int
	deletes              []string
	sts                  []string
}

func newPhotoS3Wire(t *testing.T) *photoS3Wire {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	ready, processed := now.Add(-8*time.Hour), now.Add(-8*time.Hour-time.Minute)
	b := DeliveryPhotoStorageBinding{GenerationID: uuid.New(), TenantID: uuid.New(), Country: "IN", Partition: "aws", AccountID: "123456789012",
		Region: "ap-south-1", OriginalBucket: "p4u-synthetic-photo-original", ProcessedBucket: "p4u-synthetic-photo-processed",
		UploadRoleARN: "arn:aws:iam::123456789012:role/photo-upload", ProcessorRoleARN: "arn:aws:iam::123456789012:role/photo-process",
		ErasureRoleARN: "arn:aws:iam::123456789012:role/photo-erasure"}
	b.KeyPrefix = "tenants/" + b.TenantID.String() + "/owners/"
	source, derived := sha256.Sum256([]byte("synthetic original image")), sha256.Sum256([]byte("synthetic processed image"))
	a := Asset{ID: uuid.NewString(), TenantID: b.TenantID.String(), Country: "IN", OwnerID: uuid.NewString(), ResourceID: uuid.NewString(),
		Purpose: PurposeDeliveryPhoto, ContentType: "image/jpeg", SizeBytes: 25, SHA256: hex.EncodeToString(derived[:]),
		ProcessingSourceSHA256: hex.EncodeToString(source[:]), PrivateProcessingVersion: PrivateProcessingVersion,
		CreatedAt: ready.Add(-time.Hour), ReadyAt: &ready, ProcessedAt: &processed, UploadExpiresAt: ready.Add(time.Minute), State: StateDeleted, Version: 4}
	root := objectKey(a.TenantID, a.OwnerID, a.ID)
	a.ObjectKey = root + "/" + PrivateProcessingVersion + "/" + a.ProcessingSourceSHA256
	policies, err := DeliveryPhotoBucketPolicies(b)
	if err != nil {
		t.Fatal(err)
	}
	w := &photoS3Wire{t: t, binding: b, asset: a, now: now, policies: policies, buckets: make(map[string]*photoWireBucket)}
	for _, part := range []struct {
		kind, bucket, key, checksum string
		size                        int64
	}{
		{"ORIGINAL", b.OriginalBucket, root, a.ProcessingSourceSHA256, 35}, {"PROCESSED", b.ProcessedBucket, a.ObjectKey, a.SHA256, a.SizeBytes},
	} {
		head := make(http.Header)
		sha, _ := hex.DecodeString(part.checksum)
		head.Set("Content-Type", "image/jpeg")
		head.Set("Content-Length", strconv.FormatInt(part.size, 10))
		head.Set("X-Amz-Checksum-Sha256", base64.StdEncoding.EncodeToString(sha))
		head.Set("X-Amz-Checksum-Type", "FULL_OBJECT")
		id := strings.ToLower(part.kind) + "-original-version"
		w.buckets[part.bucket] = &photoWireBucket{kind: part.kind, key: part.key, current: id, anchorVersion: id, head: head,
			versions: []ObjectVersionEntry{{VersionID: id, LastModified: ready}, {VersionID: "older-payload", LastModified: ready.Add(-time.Minute)},
				{VersionID: "older-marker", DeleteMarker: true, LastModified: ready.Add(-time.Hour)}}}
	}
	privateDir := func() string {
		p := t.TempDir()
		if err := os.Chmod(p, 0o700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	path, journalID, key := privateDir(), uuid.NewString(), bytes.Repeat([]byte{3}, 32)
	if err := mediaerasurejournal.ProvisionDeliveryPhotoDirectory(t.Context(), path, journalID, key); err != nil {
		t.Fatal(err)
	}
	w.journal, err = mediaerasurejournal.OpenDeliveryPhotoDirectory(t.Context(), path, journalID, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.journal.Close() })
	storePath, signer := privateDir(), ed25519.NewKeyFromSeed(bytes.Repeat([]byte{7}, 32))
	if err := mediaerasurejournal.ProvisionCheckpointStore(t.Context(), storePath, photoTestDescriptor, w.journal, 64, signer); err != nil {
		t.Fatal(err)
	}
	w.checkpoint, err = mediaerasurejournal.OpenCheckpointStore(t.Context(), storePath, journalID, photoTestDescriptor, signer.Public().(ed25519.PublicKey))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.checkpoint.Close() })
	w.authority, err = mediaerasurejournal.NewProtectionAuthority(w.journal, w.checkpoint, 64, signer)
	if err != nil {
		t.Fatal(err)
	}
	fingerprint, _ := b.Fingerprint()
	change := "change-" + strings.Repeat("a", 64)
	w.pending, err = w.journal.AppendPending(t.Context(), mediaerasurejournal.Pending{Anchor: mediaerasurejournal.Anchor{
		Scope:  mediaerasurejournal.Scope{TenantID: a.TenantID, Country: "IN", SubjectID: a.OwnerID, AssetID: a.ID, NamespaceID: b.GenerationID.String()},
		Cohort: mediaerasurejournal.CohortUnusedDeliveryPhoto, ResourceID: a.ResourceID, OriginalChangeID: change, RetainedRevision: 3, TombstoneRevision: 4,
		NamespaceSHA256: fingerprint, ProviderVersionID: w.buckets[b.OriginalBucket].current, ProviderSHA256: a.ProcessingSourceSHA256, LastRetainedAt: ready, UploadExpiresAt: a.UploadExpiresAt,
		PhotoBundle: mediaerasurejournal.PhotoBundleAnchor{OrderID: uuid.NewString(), CustomerID: uuid.NewString(), UsedPhotoID: uuid.NewString(), ProcessingVersion: PrivateProcessingVersion,
			DerivedVersionID: w.buckets[b.ProcessedBucket].current, DerivedSHA256: a.SHA256}},
		ApprovalChangeID: change, PolicyRevision: 1, EvidenceID: uuid.NewString(), CatalogSHA256: strings.Repeat("e", 64), AuthorizedAt: now, CutoffAt: now.Add(-time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func (w *photoS3Wire) config() aws.Config {
	return aws.Config{Region: w.binding.Region, Credentials: credentials.NewStaticCredentialsProvider(syntheticSignatureBaseKey, "synthetic-bootstrap-secret", ""), HTTPClient: &http.Client{Transport: w}}
}

func (w *photoS3Wire) purger(t *testing.T, protector DeliveryPhotoPurgeCheckpoint) *S3DeliveryPhotoPurger {
	t.Helper()
	p, err := NewS3DeliveryPhotoPurger(t.Context(), w.config(), w.binding, bytes.Repeat([]byte{9}, 32), w.journal, protector, photoTestDescriptor, func() time.Time { return w.now })
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func (w *photoS3Wire) purge(t *testing.T, p *S3DeliveryPhotoPurger) (string, error) {
	t.Helper()
	return p.PurgePhotoBundle(t.Context(), w.asset, w.pending.Pending.Lookup(), w.pending.SHA256, w.now)
}

func (w *photoS3Wire) RoundTrip(r *http.Request) (*http.Response, error) {
	w.t.Helper()
	if r.URL.Host == "sts."+w.binding.Region+".amazonaws.com" {
		return w.stsReply(r)
	}
	if r.URL.Scheme != "https" || r.Header.Get("X-Amz-Expected-Bucket-Owner") != w.binding.AccountID ||
		!strings.Contains(r.Header.Get("Authorization"), "Credential="+syntheticSignatureWorkerKey+"/") ||
		!strings.Contains(r.Header.Get("Authorization"), "x-amz-expected-bucket-owner") || r.Header.Get("X-Amz-Security-Token") != "synthetic-assumed-session" {
		w.t.Fatal("unbound provider request")
	}
	bucket := strings.TrimSuffix(r.URL.Host, ".s3."+w.binding.Region+".amazonaws.com")
	b := w.buckets[bucket]
	if b == nil {
		w.t.Fatal("request escaped bound photo buckets")
	}
	if w.readRole != "" && r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.t.Fatal("restore observer attempted mutation")
	}
	q := r.URL.Query()
	reply := func(s string) *http.Response { return signaturePurgeReply(r, http.StatusOK, s) }
	if q.Has("versions") {
		return w.list(r, b), nil
	}
	if r.URL.Path == "/" {
		switch {
		case r.Method == http.MethodHead:
			v := reply("")
			region := w.binding.Region
			if b.badConfig == "region" {
				region = "ap-south-2"
			}
			v.Header.Set("X-Amz-Bucket-Region", region)
			return v, nil
		case q.Has("tagging"):
			kind := b.kind
			if b.badConfig == "kind" {
				kind = "WRONG"
			}
			generation := w.binding.GenerationID.String()
			if b.badConfig == "generation" {
				generation = uuid.NewString()
			}
			return reply("<Tagging><TagSet><Tag><Key>" + photoStorageGenerationTag + "</Key><Value>" + generation + "</Value></Tag><Tag><Key>" + photoStorageKindTag + "</Key><Value>" + kind + "</Value></Tag></TagSet></Tagging>"), nil
		case q.Has("versioning"):
			status := "Enabled"
			if b.badConfig == "versioning" {
				status = "Suspended"
			}
			return reply("<VersioningConfiguration><Status>" + status + "</Status></VersioningConfiguration>"), nil
		case q.Has("policy"):
			policy := string(w.policies[b.kind])
			if b.badConfig == "policy" {
				policy = `{"Version":"2012-10-17","Statement":[]}`
			}
			return reply(policy), nil
		case q.Has("lifecycle"):
			if b.badConfig == "lifecycle" {
				return reply("<LifecycleConfiguration/>"), nil
			}
			return signaturePurgeError(r, 404, "NoSuchLifecycleConfiguration"), nil
		case q.Has("replication"):
			if b.badConfig == "replication" {
				return reply("<ReplicationConfiguration/>"), nil
			}
			return signaturePurgeError(r, 404, "ReplicationConfigurationNotFoundError"), nil
		case q.Has("object-lock"):
			return reply("<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled></ObjectLockConfiguration>"), nil
		}
	}
	if r.URL.Path != "/"+b.key {
		w.t.Fatal("request escaped exact photo object")
	}
	version := q.Get("versionId")
	if q.Has("retention") {
		until := w.now.Add(-time.Hour)
		if b.retained {
			until = w.now.Add(time.Hour)
		}
		return reply("<Retention><Mode>COMPLIANCE</Mode><RetainUntilDate>" + until.Format(time.RFC3339) + "</RetainUntilDate></Retention>"), nil
	}
	if q.Has("legal-hold") {
		status := "OFF"
		if b.hold {
			status = "ON"
		}
		return reply("<LegalHold><Status>" + status + "</Status></LegalHold>"), nil
	}
	switch r.Method {
	case http.MethodHead:
		if version == "" {
			version = b.current
		}
		for _, v := range b.versions {
			if v.VersionID == version && !v.DeleteMarker {
				response := reply("")
				response.Header = b.head.Clone()
				response.Header.Set("X-Amz-Version-Id", version)
				response.Header.Set("ETag", `"photo-etag"`)
				if version == strings.ToLower(b.kind)+"-barrier" || strings.HasPrefix(version, "recreated-") {
					response.Header.Set("Content-Type", barrierContentType)
					response.Header.Set("Content-Length", "0")
					response.Header.Set("X-Amz-Checksum-Sha256", signatureEmptySHA256)
					response.Header.Set("X-Amz-Meta-"+barrierMetadataKey, b.seal)
				}
				return response, nil
			}
		}
		return signaturePurgeError(r, 404, "NoSuchKey"), nil
	case http.MethodPut:
		w.requireProtected()
		var body []byte
		if r.Body != nil {
			body, _ = io.ReadAll(r.Body)
		}
		if r.Header.Get("If-Match") != `"photo-etag"` || b.current != b.anchorVersion || r.ContentLength != 0 || len(body) != 0 || q.Has("versionId") ||
			r.Header.Get("X-Amz-Checksum-Sha256") != signatureEmptySHA256 || !validSignaturePurgeDigest(r.Header.Get("X-Amz-Meta-"+barrierMetadataKey)) {
			w.t.Fatal("unconditional or nonempty barrier write")
		}
		b.seal = r.Header.Get("X-Amz-Meta-" + barrierMetadataKey)
		b.current = strings.ToLower(b.kind) + "-barrier"
		w.puts++
		b.versions = append([]ObjectVersionEntry{{VersionID: b.current, LastModified: w.now}}, b.versions...)
		if b.lateVersion {
			b.versions = append(b.versions, ObjectVersionEntry{VersionID: "late-payload", LastModified: w.now})
		}
		if b.losePut {
			b.losePut = false
			return nil, errors.New("synthetic lost barrier reply")
		}
		response := reply("")
		response.Header.Set("X-Amz-Version-Id", b.current)
		return response, nil
	case http.MethodDelete:
		w.requireProtected()
		if w.puts != 2 || version == "" || version == b.current || r.Header.Get("X-Amz-Bypass-Governance-Retention") != "" {
			w.t.Fatal("delete before both fences or barrier/retention bypass")
		}
		for i, v := range b.versions {
			if v.VersionID == version {
				b.versions = append(b.versions[:i], b.versions[i+1:]...)
				w.deletes = append(w.deletes, b.kind+":"+version)
				if b.loseDelete == version {
					b.loseDelete = ""
					return nil, errors.New("synthetic lost delete reply")
				}
				response := signaturePurgeReply(r, http.StatusNoContent, "")
				response.Header.Set("X-Amz-Version-Id", version)
				response.Header.Set("X-Amz-Delete-Marker", strconv.FormatBool(v.DeleteMarker))
				return response, nil
			}
		}
		w.t.Fatal("deleted unknown version")
	}
	w.t.Fatal("unexpected provider operation")
	return nil, nil
}

func (w *photoS3Wire) requireProtected() {
	w.t.Helper()
	head, _, err := w.checkpoint.Latest(w.t.Context())
	want := w.requiredPendingCount
	if want == 0 {
		want = 1
	}
	if err != nil || head.Checkpoint.PendingCount != want {
		w.t.Fatal("provider mutation preceded protected pending receipt", err)
	}
}

func (w *photoS3Wire) stsReply(r *http.Request) (*http.Response, error) {
	w.t.Helper()
	raw, err := io.ReadAll(r.Body)
	if err != nil || r.URL.Scheme != "https" || r.Method != http.MethodPost {
		w.t.Fatal("invalid STS request")
	}
	values, err := url.ParseQuery(string(raw))
	if err != nil {
		w.t.Fatal(err)
	}
	role, session := w.binding.ErasureRoleARN, photoPurgeRoleSession
	if w.readRole != "" {
		role, session = w.readRole, photoRestoreRoleSession
	}
	arn := "arn:aws:sts::" + w.binding.AccountID + ":assumed-role/" + role[strings.LastIndex(role, "/")+1:] + "/" + session
	if w.wrongRole {
		arn = "arn:aws:sts::" + w.binding.AccountID + ":assumed-role/photo-upload/" + session
	}
	action := values.Get("Action")
	w.sts = append(w.sts, action)
	var result string
	switch action {
	case "AssumeRole":
		if values.Get("RoleArn") != role || values.Get("RoleSessionName") != session || !strings.Contains(r.Header.Get("Authorization"), "Credential="+syntheticSignatureBaseKey+"/") {
			w.t.Fatal("wrong assumed photo role")
		}
		result = "<AssumeRoleResponse><AssumeRoleResult><AssumedRoleUser><Arn>" + arn + "</Arn><AssumedRoleId>synthetic-role</AssumedRoleId></AssumedRoleUser><Credentials><AccessKeyId>" + syntheticSignatureWorkerKey + "</AccessKeyId><SecretAccessKey>synthetic-worker-secret</SecretAccessKey><SessionToken>synthetic-assumed-session</SessionToken><Expiration>" + time.Now().UTC().Add(time.Hour).Format(time.RFC3339) + "</Expiration></Credentials></AssumeRoleResult></AssumeRoleResponse>"
	case "GetCallerIdentity":
		if !strings.Contains(r.Header.Get("Authorization"), "Credential="+syntheticSignatureWorkerKey+"/") {
			w.t.Fatal("caller identity used bootstrap credentials")
		}
		result = "<GetCallerIdentityResponse><GetCallerIdentityResult><Account>" + w.binding.AccountID + "</Account><Arn>" + arn + "</Arn><UserId>synthetic-role</UserId></GetCallerIdentityResult></GetCallerIdentityResponse>"
	default:
		w.t.Fatal("unexpected STS action")
	}
	return signaturePurgeReply(r, 200, result), nil
}

func (w *photoS3Wire) list(r *http.Request, b *photoWireBucket) *http.Response {
	w.t.Helper()
	prefix := r.URL.Query().Get("prefix")
	root := objectKey(w.asset.TenantID, w.asset.OwnerID, w.asset.ID)
	if prefix != b.key && prefix != root {
		w.t.Fatal("photo listing escaped exact owner root")
	}
	var out strings.Builder
	out.WriteString("<ListVersionsResult>")
	if !b.missingTruncation {
		fmt.Fprintf(&out, "<IsTruncated>%t</IsTruncated>", b.truncate)
	}
	row := func(v ObjectVersionEntry, key string) {
		kind := "Version"
		if v.DeleteMarker {
			kind = "DeleteMarker"
		}
		fmt.Fprintf(&out, "<%s><Key>", kind)
		_ = xml.EscapeText(&out, []byte(key))
		out.WriteString("</Key><VersionId>")
		_ = xml.EscapeText(&out, []byte(v.VersionID))
		fmt.Fprintf(&out, "</VersionId><IsLatest>%t</IsLatest><LastModified>%s</LastModified></%s>", v.VersionID == b.current, v.LastModified.Format(time.RFC3339), kind)
	}
	for _, v := range b.versions {
		if b.young && v.VersionID == "older-payload" {
			v.LastModified = w.now
		}
		row(v, b.key)
	}
	if b.extra != "" && strings.HasPrefix(b.extra, prefix) {
		row(ObjectVersionEntry{VersionID: "unexpected-path-version", LastModified: w.now.Add(-24 * time.Hour)}, b.extra)
	}
	out.WriteString("</ListVersionsResult>")
	return signaturePurgeReply(r, 200, out.String())
}

type photoDeniedCheckpoint struct{}

func (photoDeniedCheckpoint) ProtectReceipt(context.Context, string, string, mediaerasurejournal.Lookup, string, string) error {
	return errors.New("synthetic checkpoint outage")
}

func TestS3PhotoBundlePurgeAndIndependentRestore(t *testing.T) {
	w := newPhotoS3Wire(t)
	p := w.purger(t, w.authority)
	proof, err := w.purge(t, p)
	if err != nil || !validSignaturePurgeDigest(proof) || w.puts != 2 || len(w.deletes) != 6 {
		t.Fatal("two-object purge failed", err, w.puts, len(w.deletes))
	}
	for _, b := range w.buckets {
		if len(b.versions) != 1 || b.versions[0].VersionID != b.current || b.seal == "" {
			t.Fatal("photo payload or markers remained")
		}
	}
	verified, err := w.journal.AppendVerified(t.Context(), mediaerasurejournal.Verified{Lookup: w.pending.Pending.Lookup(), PendingSHA256: w.pending.SHA256, ObservedAt: w.now, ProofSHA256: proof})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := w.purge(t, p); err != nil || got != proof || w.puts != 2 || len(w.deletes) != 6 {
		t.Fatal("verified retry changed provider state", err)
	}
	head, _, err := w.checkpoint.Latest(t.Context())
	if err != nil || head.Checkpoint.VerifiedCount != 1 {
		t.Fatal("verified receipt was not protected", err)
	}
	w.readRole = "arn:aws:iam::123456789012:role/photo-reader"
	v, err := NewS3DeliveryPhotoRestoreVerifier(t.Context(), w.config(), w.binding, w.readRole, bytes.Repeat([]byte{9}, 32), func() time.Time { return w.now })
	if err != nil {
		t.Fatal(err)
	}
	status := mediaerasurejournal.Status{Pending: w.pending, Verified: &verified}
	if got, at, err := v.VerifyPhotoBundleRestore(t.Context(), status); err != nil || !validSignaturePurgeDigest(got) || !at.Equal(w.now) {
		t.Fatal("complete bundle restore observation failed", err)
	}
	if recovered, err := v.VerifyPendingPhotoBundleRestore(t.Context(), w.pending); err != nil || recovered.ProofSHA256 != proof {
		t.Fatal("lost verified response did not recover exact bundle", err)
	}
	processed := w.buckets[w.binding.ProcessedBucket]
	processed.versions = append(processed.versions, ObjectVersionEntry{VersionID: "restored-derived-payload", LastModified: w.now.Add(-24 * time.Hour)})
	if got, _, err := v.VerifyPhotoBundleRestore(t.Context(), status); err == nil || got != "" {
		t.Fatal("restore admitted old derived bytes")
	}
	if _, err := v.VerifyPendingPhotoBundleRestore(t.Context(), w.pending); err == nil {
		t.Fatal("pending recovery admitted old derived bytes")
	}
	processed.versions = processed.versions[:1]
	processed.current = "recreated-derived-barrier"
	processed.versions[0].VersionID = processed.current
	if got, _, err := v.VerifyPhotoBundleRestore(t.Context(), status); err == nil || got != "" {
		t.Fatal("restore admitted recreated marker identity")
	}
}

func TestS3PhotoBundleBlocksBothObjectsBeforeMutation(t *testing.T) {
	for _, name := range []string{"hold", "retention", "age", "checksum", "derived-size", "extra-path", "truncated", "missing-truncation", "null-version", "foreign-binding", "checkpoint"} {
		t.Run(name, func(t *testing.T) {
			w := newPhotoS3Wire(t)
			b := w.buckets[w.binding.ProcessedBucket]
			var protector DeliveryPhotoPurgeCheckpoint = w.authority
			switch name {
			case "hold":
				b.hold = true
			case "retention":
				b.retained = true
			case "age":
				b.young = true
			case "checksum":
				b.head.Set("X-Amz-Checksum-Sha256", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32)))
			case "derived-size":
				b.head.Set("Content-Length", "26")
			case "extra-path":
				b.extra = objectKey(w.asset.TenantID, w.asset.OwnerID, w.asset.ID) + "/unrecorded-version/image"
			case "truncated":
				b.truncate = true
			case "missing-truncation":
				b.missingTruncation = true
			case "null-version":
				b.versions[1].VersionID = "null"
			case "foreign-binding":
				w.binding.GenerationID = uuid.New()
			case "checkpoint":
				protector = photoDeniedCheckpoint{}
			}
			p := w.purger(t, protector)
			if got, err := w.purge(t, p); err == nil || got != "" || w.puts != 0 || len(w.deletes) != 0 {
				t.Fatal("incomplete bundle or protection allowed mutation", err, w.puts, len(w.deletes))
			}
		})
	}
}

func TestS3PhotoBundleRecoversLostProviderResponses(t *testing.T) {
	for _, part := range []string{"ORIGINAL", "PROCESSED"} {
		t.Run(part, func(t *testing.T) {
			w := newPhotoS3Wire(t)
			var b *photoWireBucket
			for _, candidate := range w.buckets {
				if candidate.kind == part {
					b = candidate
				}
			}
			b.losePut = true
			b.loseDelete = b.anchorVersion
			p := w.purger(t, w.authority)
			if got, err := w.purge(t, p); err == nil || got != "" || len(w.deletes) != 0 {
				t.Fatal("lost barrier reply advanced deletion")
			}
			if got, err := w.purge(t, p); err == nil || got != "" {
				t.Fatal("lost delete reply reported success")
			}
			if got, err := w.purge(t, p); err != nil || !validSignaturePurgeDigest(got) || w.puts != 2 || len(w.deletes) != 6 {
				t.Fatal("exact retry could not complete both objects", err, w.puts, len(w.deletes))
			}
		})
	}
}

func TestS3PhotoBundleRejectsProviderDriftAndUnreviewedWrites(t *testing.T) {
	for _, name := range []string{"region", "generation", "kind", "versioning", "policy", "lifecycle", "replication", "wrong-role", "late-version", "neighbor"} {
		t.Run(name, func(t *testing.T) {
			w := newPhotoS3Wire(t)
			b := w.buckets[w.binding.ProcessedBucket]
			if name == "wrong-role" {
				w.wrongRole = true
				if _, err := NewS3DeliveryPhotoPurger(t.Context(), w.config(), w.binding, bytes.Repeat([]byte{9}, 32), w.journal, w.authority, photoTestDescriptor, func() time.Time { return w.now }); err == nil {
					t.Fatal("wrong assumed role admitted")
				}
				return
			}
			p := w.purger(t, w.authority)
			if name == "late-version" {
				b.lateVersion = true
			} else if name == "neighbor" {
				b.extra = objectKey(w.asset.TenantID, w.asset.OwnerID, w.asset.ID) + "-neighbor"
			} else {
				b.badConfig = name
			}
			got, err := w.purge(t, p)
			if name == "neighbor" {
				if err != nil || !validSignaturePurgeDigest(got) || len(w.deletes) != 6 {
					t.Fatal("prefix neighbor affected exact-key deletion", err)
				}
				return
			}
			if err == nil || got != "" || len(w.deletes) != 0 {
				t.Fatal("provider drift or unreviewed write accepted", err)
			}
			if name != "late-version" && w.puts != 0 {
				t.Fatal("readiness drift mutated provider")
			}
		})
	}
}

func TestS3PhotoBundleIndiaBindingAndReaderSeparation(t *testing.T) {
	w := newPhotoS3Wire(t)
	fingerprint, err := w.binding.Fingerprint()
	if err != nil || !validSignaturePurgeDigest(fingerprint) {
		t.Fatal(err)
	}
	for _, mutate := range []func(*DeliveryPhotoStorageBinding){
		func(b *DeliveryPhotoStorageBinding) { b.Country = "NG" }, func(b *DeliveryPhotoStorageBinding) { b.Country = "US" },
		func(b *DeliveryPhotoStorageBinding) { b.ProcessedBucket = b.OriginalBucket }, func(b *DeliveryPhotoStorageBinding) { b.ProcessorRoleARN = b.UploadRoleARN },
		func(b *DeliveryPhotoStorageBinding) { b.KeyPrefix += "unreviewed/" }, func(b *DeliveryPhotoStorageBinding) { b.ErasureRoleARN = "arn:aws:iam::999999999999:role/foreign" },
	} {
		b := w.binding
		mutate(&b)
		if _, err := b.Fingerprint(); err == nil {
			t.Fatal("non-India or ambiguous namespace binding accepted")
		}
	}
	for _, role := range []string{w.binding.UploadRoleARN, w.binding.ProcessorRoleARN, w.binding.ErasureRoleARN, "arn:aws:iam::999999999999:role/reader"} {
		if _, err := NewS3DeliveryPhotoRestoreVerifier(t.Context(), w.config(), w.binding, role, bytes.Repeat([]byte{9}, 32), func() time.Time { return w.now }); err == nil {
			t.Fatal("writer or foreign restore role admitted")
		}
	}
	config := w.config()
	config.BaseEndpoint = aws.String("https://unreviewed.invalid")
	if _, err := NewS3DeliveryPhotoPurger(t.Context(), config, w.binding, bytes.Repeat([]byte{9}, 32), w.journal, w.authority, photoTestDescriptor, func() time.Time { return w.now }); err == nil {
		t.Fatal("custom storage endpoint admitted")
	}
}

func TestS3PhotoBundleVerifiedRetryCannotEraseRestoredBytes(t *testing.T) {
	for _, kind := range []string{"ORIGINAL", "PROCESSED"} {
		t.Run(kind, func(t *testing.T) {
			w := newPhotoS3Wire(t)
			p := w.purger(t, w.authority)
			proof, err := w.purge(t, p)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := w.journal.AppendVerified(t.Context(), mediaerasurejournal.Verified{Lookup: w.pending.Pending.Lookup(),
				PendingSHA256: w.pending.SHA256, ObservedAt: w.now, ProofSHA256: proof}); err != nil {
				t.Fatal(err)
			}
			for _, b := range w.buckets {
				if b.kind == kind {
					b.versions = append(b.versions, ObjectVersionEntry{VersionID: "restored-old-payload", LastModified: w.now.Add(-24 * time.Hour)})
				}
			}
			if got, err := w.purge(t, p); err == nil || got != "" || w.puts != 2 || len(w.deletes) != 6 {
				t.Fatal("verified retry erased or accepted restored bytes", err)
			}
		})
	}
}

func TestS3PhotoBundleRestoreRequiresBothObjectsAndAuthenticReceipts(t *testing.T) {
	for _, name := range []string{"original-data", "processed-data", "original-historical-data", "original-missing", "processed-missing", "bad-seal", "extra-path", "tampered-pending", "tampered-verified", "prior-observation", "provider-drift"} {
		t.Run(name, func(t *testing.T) {
			w := newPhotoS3Wire(t)
			proof, err := w.purge(t, w.purger(t, w.authority))
			if err != nil {
				t.Fatal(err)
			}
			// Observe before VERIFIED exists: only complete two-object absence
			// may recover the lost response, using the same bundle proof.
			w.readRole = "arn:aws:iam::123456789012:role/photo-reader"
			v, err := NewS3DeliveryPhotoRestoreVerifier(t.Context(), w.config(), w.binding, w.readRole, bytes.Repeat([]byte{9}, 32), func() time.Time { return w.now })
			if err != nil {
				t.Fatal(err)
			}
			recovered, err := v.VerifyPendingPhotoBundleRestore(t.Context(), w.pending)
			if err != nil || recovered.ProofSHA256 != proof {
				t.Fatal("exact completed purge could not recover missing receipt", err)
			}
			verified, err := w.journal.AppendVerified(t.Context(), recovered)
			if err != nil {
				t.Fatal(err)
			}
			status := mediaerasurejournal.Status{Pending: w.pending, Verified: &verified}
			original, processed := w.buckets[w.binding.OriginalBucket], w.buckets[w.binding.ProcessedBucket]
			switch name {
			case "original-data":
				original.current = original.anchorVersion
				original.versions = append(original.versions, ObjectVersionEntry{VersionID: original.anchorVersion, LastModified: w.now.Add(-24 * time.Hour)})
			case "processed-data":
				processed.current = processed.anchorVersion
				processed.versions = append(processed.versions, ObjectVersionEntry{VersionID: processed.anchorVersion, LastModified: w.now.Add(-24 * time.Hour)})
			case "original-historical-data":
				original.versions = append(original.versions, ObjectVersionEntry{VersionID: "restored-old-original", LastModified: w.now.Add(-24 * time.Hour)})
			case "original-missing":
				original.versions = nil
			case "processed-missing":
				processed.versions = nil
			case "bad-seal":
				processed.seal = strings.Repeat("a", 64)
			case "extra-path":
				original.extra = original.key + "/unrecorded"
			case "tampered-pending":
				status.Pending.Pending.Anchor.PhotoBundle.OrderID = uuid.NewString()
			case "tampered-verified":
				status.Verified.Verified.ProofSHA256 = strings.Repeat("a", 64)
			case "prior-observation":
				v.provider.clock = func() time.Time { return w.now.Add(-time.Second) }
			case "provider-drift":
				processed.badConfig = "policy"
			}
			if got, _, err := v.VerifyPhotoBundleRestore(t.Context(), status); err == nil || got != "" || w.puts != 2 || len(w.deletes) != 6 {
				t.Fatal("incomplete or unauthenticated restored bundle accepted", err)
			}
		})
	}
}
