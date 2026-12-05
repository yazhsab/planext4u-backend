//go:build linux || darwin

package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

const photoTestRecoveryRole = "arn:aws:iam::123456789012:role/photo-recovery"
const photoTestRecoveryRead = "arn:aws:iam::123456789012:role/photo-recovery-observer"

type photoRecoveryAuthorityFunc func(context.Context, PhotoBundleRecoveryRequest, func(context.Context, PhotoBundleRecoveryAuthorization) error) error

func (f photoRecoveryAuthorityFunc) WithExclusivePhotoRecovery(ctx context.Context, request PhotoBundleRecoveryRequest, apply func(context.Context, PhotoBundleRecoveryAuthorization) error) error {
	return f(ctx, request, apply)
}

type photoRecoveryWireSession struct {
	phase, arn string
	statement  signatureRecoveryPolicyStatement
}

type photoRecoveryWire struct {
	*photoS3Wire
	issued         map[string]photoRecoveryWireSession
	policies       []signatureRecoveryPolicyStatement
	onIssue        func(string)
	afterMutation  func(*http.Request)
	afterRead      func(*http.Request)
	wrongIdentity  string
	insideCallback bool
}

func (w *photoRecoveryWire) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host == "sts."+w.binding.Region+".amazonaws.com" {
		return w.sts(r)
	}
	authorization := r.Header.Get("Authorization")
	var key string
	var issued photoRecoveryWireSession
	for candidate, session := range w.issued {
		if strings.Contains(authorization, "Credential="+candidate+"/") {
			key, issued = candidate, session
			break
		}
	}
	if key == "" {
		w.t.Fatal("request used unissued or bootstrap credentials")
	}
	if r.Method == http.MethodPut || r.Method == http.MethodDelete {
		bucket := strings.TrimSuffix(r.URL.Host, ".s3."+w.binding.Region+".amazonaws.com")
		resource := "arn:" + w.binding.Partition + ":s3:::" + bucket + r.URL.Path
		if !w.insideCallback || issued.statement.Resource != resource || issued.statement.Effect != "Allow" {
			w.t.Fatal("mutation escaped held callback or exact session resource")
		}
		conditions := issued.statement.Condition["StringEquals"]
		switch r.Method {
		case http.MethodPut:
			if issued.phase != "PUT" || issued.statement.Action != "s3:PutObject" || len(conditions) != 1 ||
				conditions["s3:if-match"] != r.Header.Get("If-Match") || r.Header.Get("If-None-Match") != "" ||
				!strings.Contains(authorization, "if-match") || !strings.Contains(authorization, "x-amz-checksum-sha256") || r.Header.Get("Content-Type") != barrierContentType {
				w.t.Fatal("PUT exceeded exact conditional empty-barrier session")
			}
		case http.MethodDelete:
			if issued.phase != "DELETE" || issued.statement.Action != "s3:DeleteObjectVersion" || len(conditions) != 1 ||
				conditions["s3:VersionId"] == "" || conditions["s3:VersionId"] != r.URL.Query().Get("versionId") || r.Header.Get("X-Amz-Bypass-Governance-Retention") != "" {
				w.t.Fatal("DELETE exceeded exact approved-version session")
			}
		}
	} else if issued.phase != "READ" || r.Method != http.MethodGet && r.Method != http.MethodHead ||
		r.Method == http.MethodGet && r.URL.Path != "/" && !r.URL.Query().Has("retention") && !r.URL.Query().Has("legal-hold") {
		w.t.Fatal("mutation session attempted reads or recovery fetched an object body")
	}
	forBase := r.Clone(r.Context())
	forBase.Header.Set("Authorization", strings.Replace(authorization, key, syntheticSignatureWorkerKey, 1))
	response, err := w.photoS3Wire.RoundTrip(forBase)
	if err == nil && w.afterMutation != nil && (r.Method == http.MethodPut || r.Method == http.MethodDelete) {
		w.afterMutation(r)
	}
	if err == nil && w.afterRead != nil && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		w.afterRead(r)
	}
	return response, err
}

func (w *photoRecoveryWire) sts(r *http.Request) (*http.Response, error) {
	raw, err := io.ReadAll(r.Body)
	values, parseErr := url.ParseQuery(string(raw))
	if err != nil || parseErr != nil || r.Method != http.MethodPost || r.URL.Scheme != "https" {
		w.t.Fatal("invalid regional STS request")
	}
	authorization := r.Header.Get("Authorization")
	switch values.Get("Action") {
	case "AssumeRole":
		if !strings.Contains(authorization, "Credential="+syntheticSignatureBaseKey+"/") {
			w.t.Fatal("session credentials attempted another role assumption")
		}
		role, session := values.Get("RoleArn"), values.Get("RoleSessionName")
		issued := photoRecoveryWireSession{phase: "READ"}
		switch session {
		case photoRecoveryReadSession, photoRestoreRoleSession:
			if role != photoTestRecoveryRead || values.Get("Policy") != "" {
				w.t.Fatal("reader role acquired a mutation policy")
			}
		case "planext4u-photo-recovery-put", "planext4u-photo-recovery-delete":
			if role != photoTestRecoveryRole || values.Get("DurationSeconds") != "900" {
				w.t.Fatal("mutation role or bounded session duration changed")
			}
			var policy struct {
				Version   string
				Statement []signatureRecoveryPolicyStatement
			}
			if err := json.Unmarshal([]byte(values.Get("Policy")), &policy); err != nil || policy.Version != "2012-10-17" || len(policy.Statement) != 1 {
				w.t.Fatal("mutation policy widened or missing")
			}
			issued.statement = policy.Statement[0]
			issued.phase = strings.ToUpper(session[strings.LastIndex(session, "-")+1:])
			w.policies = append(w.policies, issued.statement)
			if w.onIssue != nil {
				w.onIssue(issued.phase)
			}
		default:
			w.t.Fatal("unexpected assumed role session", session)
		}
		issued.arn = "arn:aws:sts::" + w.binding.AccountID + ":assumed-role/" + role[strings.LastIndex(role, "/")+1:] + "/" + session
		access := fmt.Sprintf("SYNTHETIC_PHOTO_RECOVERY_%s_%d", issued.phase, len(w.issued)+1)
		w.issued[access] = issued
		body := "<AssumeRoleResponse><AssumeRoleResult><Credentials><AccessKeyId>" + access + "</AccessKeyId><SecretAccessKey>synthetic-secret</SecretAccessKey><SessionToken>synthetic-assumed-session</SessionToken><Expiration>" + time.Now().Add(15*time.Minute).UTC().Format(time.RFC3339) + "</Expiration></Credentials></AssumeRoleResult></AssumeRoleResponse>"
		return signaturePurgeReply(r, http.StatusOK, body), nil
	case "GetCallerIdentity":
		for access, issued := range w.issued {
			if strings.Contains(authorization, "Credential="+access+"/") {
				arn := issued.arn
				if issued.phase == w.wrongIdentity {
					arn = "arn:aws:sts::" + w.binding.AccountID + ":assumed-role/unrelated/synthetic"
				}
				return signaturePurgeReply(r, http.StatusOK, "<GetCallerIdentityResponse><GetCallerIdentityResult><Account>"+w.binding.AccountID+"</Account><Arn>"+arn+"</Arn></GetCallerIdentityResult></GetCallerIdentityResponse>"), nil
			}
		}
	}
	w.t.Fatal("unexpected STS action or caller")
	return nil, nil
}

type photoRecoveryFixture struct {
	wire                *photoRecoveryWire
	cfg                 S3PhotoBundleRecoveryConfig
	base                aws.Config
	broker              *S3PhotoBundleRecoveryBroker
	request             PhotoBundleRecoveryRequest
	auth                PhotoBundleRecoveryAuthorization
	authorized, fenced  bool
	loseAcknowledgement bool
}

func newPhotoRecoveryFixture(t *testing.T) *photoRecoveryFixture {
	t.Helper()
	w := newPhotoS3Wire(t)
	for _, bucket := range w.buckets {
		bucket.versions = bucket.versions[:1]
	}
	if err := w.authority.ProtectReceipt(t.Context(), w.journal.JournalID(), photoTestDescriptor, w.pending.Pending.Lookup(), w.pending.SHA256, ""); err != nil {
		t.Fatal(err)
	}
	_, ref, err := w.checkpoint.Latest(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	prior := w.pending
	w.now = w.now.Add(2 * time.Second)
	candidate := prior.Pending
	candidate.ApprovalChangeID, candidate.PolicyRevision, candidate.AuthorizedAt = "change-"+strings.Repeat("b", 64), candidate.PolicyRevision+1, w.now
	candidate.EvidenceID = uuid.NewString()
	pending, err := w.journal.AppendPending(t.Context(), candidate)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.authority.ProtectReceipt(t.Context(), w.journal.JournalID(), photoTestDescriptor, pending.Pending.Lookup(), pending.SHA256, ""); err != nil {
		t.Fatal(err)
	}
	w.requiredPendingCount = 2
	wire := &photoRecoveryWire{photoS3Wire: w, issued: make(map[string]photoRecoveryWireSession)}
	f := &photoRecoveryFixture{wire: wire, cfg: S3PhotoBundleRecoveryConfig{Binding: w.binding, RecoveryRoleARN: photoTestRecoveryRole, RecoveryWritersFenced: true}, authorized: true, fenced: true}
	w.policies, err = DeliveryPhotoRecoveryBucketPolicies(f.cfg)
	if err != nil {
		t.Fatal(err)
	}
	f.base = w.config()
	f.base.HTTPClient = &http.Client{Transport: wire}
	f.request = PhotoBundleRecoveryRequest{RestoreID: uuid.NewString(), OriginalPendingSHA256: prior.SHA256, PendingSHA256: pending.SHA256}
	f.auth = PhotoBundleRecoveryAuthorization{Pin: mediaerasurejournal.RestorePin{RestoreID: f.request.RestoreID, Scope: mediaerasurejournal.RestoreScope{TenantID: prior.Pending.Anchor.Scope.TenantID, Country: "IN", NamespaceID: prior.Pending.Anchor.Scope.NamespaceID, NamespaceSHA256: prior.Pending.Anchor.NamespaceSHA256}, JournalID: w.journal.JournalID(), JournalSHA256: photoTestDescriptor, Checkpoint: ref},
		OriginalPending: prior, Pending: pending, Asset: w.asset, OriginalMetadata: ObjectMetadata{ContentType: "image/jpeg", SizeBytes: 35, SHA256: w.asset.ProcessingSourceSHA256}, Cutoff: pending.Pending.CutoffAt,
		CheckExclusive: func(ctx context.Context) error {
			if !f.fenced {
				return ErrPrivateUploadWriteFenceRequired
			}
			return ctx.Err()
		}}
	f.broker, err = f.newBroker(t, f.cfg)
	if err != nil || len(wire.policies) != 0 || len(wire.issued) != 1 {
		t.Fatal("recovery startup escaped its reader role", err)
	}
	return f
}

func (f *photoRecoveryFixture) newBroker(t *testing.T, cfg S3PhotoBundleRecoveryConfig) (*S3PhotoBundleRecoveryBroker, error) {
	t.Helper()
	authority := photoRecoveryAuthorityFunc(func(ctx context.Context, request PhotoBundleRecoveryRequest, apply func(context.Context, PhotoBundleRecoveryAuthorization) error) error {
		if !f.authorized || request != f.request {
			return ErrVersionPurgeBlocked
		}
		f.wire.insideCallback = true
		defer func() { f.wire.insideCallback = false }()
		if err := apply(ctx, f.auth); err != nil {
			return err
		}
		if f.loseAcknowledgement {
			return ErrDependency
		}
		return nil
	})
	return NewS3PhotoBundleRecoveryBroker(t.Context(), f.base, cfg, photoTestRecoveryRead, bytes.Repeat([]byte{9}, 32), authority, func() time.Time { return f.wire.now })
}

func TestPhotoBundleRecoveryUsesBothExactScopedSessionsAndIndependentVerifier(t *testing.T) {
	f := newPhotoRecoveryFixture(t)
	proof, err := f.broker.RecoverPhotoBundle(t.Context(), f.request)
	if err != nil || !validSignaturePurgeDigest(proof) || f.wire.puts != 2 || len(f.wire.deletes) != 2 || len(f.wire.policies) != 4 {
		t.Fatal("two-object recovery failed", proof, err, f.wire.puts, f.wire.deletes, f.wire.policies)
	}
	for _, bucket := range f.wire.buckets {
		if len(bucket.versions) != 1 || bucket.versions[0].VersionID != bucket.current {
			t.Fatal("provider did not retain one authenticated barrier per key")
		}
	}
	verifier, err := NewS3PhotoBundleRecoveryVerifier(t.Context(), f.base, f.cfg, photoTestRecoveryRead, bytes.Repeat([]byte{9}, 32), func() time.Time { return f.wire.now })
	if err != nil {
		t.Fatal(err)
	}
	verified, err := verifier.VerifyPendingPhotoBundleRestore(t.Context(), f.auth.Pending)
	if err != nil || verified.ProofSHA256 != proof || verified.PendingSHA256 != f.request.PendingSHA256 {
		t.Fatal("independent verifier did not reproduce the exact bundle proof", verified, err)
	}
	if again, err := f.broker.RecoverPhotoBundle(t.Context(), f.request); err != nil || again != proof || f.wire.puts != 2 || len(f.wire.deletes) != 2 || len(f.wire.policies) != 4 {
		t.Fatal("completed retry performed a new mutation", again, err)
	}
}

func TestPhotoBundleRecoveryPreflightsBothBucketsBeforeEveryMutation(t *testing.T) {
	for _, kind := range []string{"ORIGINAL", "PROCESSED"} {
		for _, fault := range []string{"hold", "retention", "young", "extra-version", "marker", "path", "truncated", "missing-truncation", "checksum", "size", "policy", "lifecycle", "replication", "versioning", "generation", "region"} {
			t.Run(kind+"/"+fault, func(t *testing.T) {
				f := newPhotoRecoveryFixture(t)
				var bucket *photoWireBucket
				for _, candidate := range f.wire.buckets {
					if candidate.kind == kind {
						bucket = candidate
					}
				}
				switch fault {
				case "hold":
					bucket.hold = true
				case "retention":
					bucket.retained = true
				case "young":
					bucket.versions[0].LastModified = f.wire.now
				case "extra-version":
					bucket.versions = append(bucket.versions, ObjectVersionEntry{VersionID: "unapproved-older", LastModified: f.wire.now.Add(-24 * time.Hour)})
				case "marker":
					bucket.versions = append(bucket.versions, ObjectVersionEntry{VersionID: "unapproved-marker", DeleteMarker: true, LastModified: f.wire.now.Add(-24 * time.Hour)})
				case "path":
					bucket.extra = bucket.key + "/unapproved"
				case "truncated":
					bucket.truncate = true
				case "missing-truncation":
					bucket.missingTruncation = true
				case "checksum":
					bucket.head.Set("X-Amz-Checksum-Sha256", signatureEmptySHA256)
				case "size":
					bucket.head.Set("Content-Length", "36")
				default:
					bucket.badConfig = fault
				}
				if proof, err := f.broker.RecoverPhotoBundle(t.Context(), f.request); err == nil || proof != "" || f.wire.puts != 0 || len(f.wire.deletes) != 0 || len(f.wire.policies) != 0 {
					t.Fatal("unsafe preflight admitted a mutation session or effect", proof, err)
				}
			})
		}
	}
}

func TestPhotoRecoveryInventoryBindsOlderVersionsAndMarkersWithoutMutation(t *testing.T) {
	f := newPhotoRecoveryFixture(t)
	older := f.wire.now.Add(-24 * time.Hour)
	for _, bucket := range f.wire.buckets {
		bucket.versions = append(bucket.versions,
			ObjectVersionEntry{VersionID: "older-payload", LastModified: older},
			ObjectVersionEntry{VersionID: "delete-marker", DeleteMarker: true, LastModified: older})
	}
	inspect := func() PhotoRecoveryInventory {
		t.Helper()
		inventory, err := f.broker.reader.InspectPhotoBundleRecovery(t.Context(), f.request, f.broker.authority)
		if err != nil {
			t.Fatal(err)
		}
		return inventory
	}
	first := inspect()
	again := inspect()
	if !reflect.DeepEqual(first, again) || first.CutoffAt != f.auth.Cutoff {
		t.Fatal("unchanged inventory did not produce the same observation")
	}
	for bucket, part := range map[string]PhotoRecoveryObjectInventory{
		f.cfg.Binding.OriginalBucket: first.Original, f.cfg.Binding.ProcessedBucket: first.Processed,
	} {
		want := f.wire.buckets[bucket].current
		if part.CurrentVersionID != want || part.BarrierCurrent || len(part.Versions) != 3 ||
			part.Versions[0] != (PhotoRecoveryVersion{VersionID: "delete-marker", DeleteMarker: true, LastModified: older}) ||
			part.Versions[1] != (PhotoRecoveryVersion{VersionID: "older-payload", LastModified: older}) || part.Versions[2].VersionID != want {
			t.Fatal("exact current version, history, or marker missing from inventory", part)
		}
	}
	if f.wire.puts != 0 || len(f.wire.deletes) != 0 || len(f.wire.policies) != 0 {
		t.Fatal("inspection initiated provider mutations")
	}
	if _, err := f.broker.RecoverPhotoBundle(t.Context(), f.request); !errors.Is(err, ErrVersionPurgeBlocked) || len(f.wire.policies) != 0 {
		t.Fatal("inspection widened the existing deletion approval", err)
	}
}

func TestPhotoRecoveryInventoryRequiresRetentionAndStableProviderScope(t *testing.T) {
	for _, fault := range []string{"legal-hold", "retention", "too-young", "truncated", "foreign-path", "changed-version", "lost-fence", "wrong-receipt"} {
		t.Run(fault, func(t *testing.T) {
			f := newPhotoRecoveryFixture(t)
			processed := f.wire.buckets[f.cfg.Binding.ProcessedBucket]
			older := f.wire.now.Add(-24 * time.Hour)
			processed.versions = append(processed.versions, ObjectVersionEntry{VersionID: "historical-version", LastModified: older})
			switch fault {
			case "legal-hold":
				processed.hold = true
			case "retention":
				processed.retained = true
			case "too-young":
				processed.versions[1].LastModified = f.wire.now
			case "truncated":
				processed.truncate = true
			case "foreign-path":
				processed.extra = processed.key + "/unexpected"
			case "changed-version", "lost-fence":
				f.wire.afterRead = func(r *http.Request) {
					if r.URL.Query().Get("prefix") != processed.key || !r.URL.Query().Has("versions") {
						return
					}
					f.wire.afterRead = nil
					if fault == "lost-fence" {
						f.fenced = false
					} else {
						processed.versions = append(processed.versions, ObjectVersionEntry{VersionID: "late-version", LastModified: older})
					}
				}
			case "wrong-receipt":
				f.request.PendingSHA256 = strings.Repeat("0", 64)
			}
			inventory, err := f.broker.reader.InspectPhotoBundleRecovery(t.Context(), f.request, f.broker.authority)
			if err == nil || !inventory.CutoffAt.IsZero() || f.wire.puts != 0 || len(f.wire.deletes) != 0 || len(f.wire.policies) != 0 {
				t.Fatal("unsafe observation yielded review evidence or mutation authority", inventory, err)
			}
		})
	}
}

func TestPhotoBundleRecoveryRecoversAmbiguousProviderAndBrokerReplies(t *testing.T) {
	for _, fault := range []string{"original-put", "processed-put", "original-delete", "processed-delete", "broker-reply"} {
		t.Run(fault, func(t *testing.T) {
			f := newPhotoRecoveryFixture(t)
			switch fault {
			case "original-put":
				f.wire.buckets[f.cfg.Binding.OriginalBucket].losePut = true
			case "processed-put":
				f.wire.buckets[f.cfg.Binding.ProcessedBucket].losePut = true
			case "original-delete":
				b := f.wire.buckets[f.cfg.Binding.OriginalBucket]
				b.loseDelete = b.anchorVersion
			case "processed-delete":
				b := f.wire.buckets[f.cfg.Binding.ProcessedBucket]
				b.loseDelete = b.anchorVersion
			case "broker-reply":
				f.loseAcknowledgement = true
			}
			if proof, err := f.broker.RecoverPhotoBundle(t.Context(), f.request); err == nil || proof != "" {
				t.Fatal("ambiguous response claimed completion", proof, err)
			}
			f.loseAcknowledgement = false
			proof, err := f.broker.RecoverPhotoBundle(t.Context(), f.request)
			if err != nil || !validSignaturePurgeDigest(proof) || f.wire.puts != 2 || len(f.wire.deletes) != 2 {
				t.Fatal("exact two-object retry changed barriers or deleted twice", proof, err, f.wire.puts, f.wire.deletes)
			}
		})
	}
}

func TestPhotoBundleRecoveryRechecksFencesAndProviderIdentityAfterSessionWaits(t *testing.T) {
	for _, fault := range []string{"revoked-owner", "missing-fence", "fence-after-put-session", "fence-after-delete-session", "policy-after-put-session", "policy-after-delete-session", "wrong-put-identity", "wrong-delete-identity", "new-version-after-first-barrier", "hold-after-first-barrier"} {
		t.Run(fault, func(t *testing.T) {
			f := newPhotoRecoveryFixture(t)
			switch fault {
			case "revoked-owner":
				f.authorized = false
			case "missing-fence":
				f.fenced = false
			case "fence-after-put-session":
				f.wire.onIssue = func(phase string) {
					if phase == "PUT" {
						f.fenced = false
					}
				}
			case "fence-after-delete-session":
				f.wire.onIssue = func(phase string) {
					if phase == "DELETE" {
						f.fenced = false
					}
				}
			case "wrong-put-identity":
				f.wire.wrongIdentity = "PUT"
			case "wrong-delete-identity":
				f.wire.wrongIdentity = "DELETE"
			case "new-version-after-first-barrier":
				f.wire.buckets[f.cfg.Binding.OriginalBucket].lateVersion = true
			case "policy-after-put-session", "policy-after-delete-session":
				f.wire.onIssue = func(phase string) {
					if phase == "PUT" && fault == "policy-after-put-session" || phase == "DELETE" && fault == "policy-after-delete-session" {
						f.wire.photoS3Wire.policies, _ = DeliveryPhotoBucketPolicies(f.cfg.Binding)
					}
				}
			case "hold-after-first-barrier":
				f.wire.afterMutation = func(r *http.Request) {
					if r.Method == http.MethodPut {
						f.wire.buckets[f.cfg.Binding.ProcessedBucket].hold = true
					}
				}
			}
			if proof, err := f.broker.RecoverPhotoBundle(t.Context(), f.request); err == nil || proof != "" || len(f.wire.deletes) != 0 {
				t.Fatal("revoked or changed authority reached version deletion", proof, err, f.wire.deletes)
			}
		})
	}
}

func TestPhotoBundleRecoveryPreservesUnexpectedBytesRestoredDuringDeletion(t *testing.T) {
	f := newPhotoRecoveryFixture(t)
	f.wire.afterMutation = func(r *http.Request) {
		if r.Method != http.MethodDelete {
			return
		}
		b := f.wire.buckets[f.cfg.Binding.ProcessedBucket]
		b.versions = append(b.versions, ObjectVersionEntry{VersionID: "restored-future-payload", LastModified: f.wire.now})
	}
	if proof, err := f.broker.RecoverPhotoBundle(t.Context(), f.request); err == nil || proof != "" || len(f.wire.deletes) != 1 {
		t.Fatal("newly restored bytes were deleted or completion was claimed", proof, err, f.wire.deletes)
	}
	for _, deleted := range f.wire.deletes {
		if strings.Contains(deleted, "restored-future-payload") {
			t.Fatal("unapproved restored payload was deleted")
		}
	}
}

func TestPhotoBundleRecoveryPoliciesFenceEveryOrdinaryWriter(t *testing.T) {
	f := newPhotoRecoveryFixture(t)
	policies, err := DeliveryPhotoRecoveryBucketPolicies(f.cfg)
	if err != nil {
		t.Fatal(err)
	}
	for kind, encoded := range policies {
		var policy struct {
			Statement []struct {
				Sid, Effect, Principal, Resource string
				Action                           []string
				Condition                        map[string]map[string]any
			}
		}
		if json.Unmarshal(encoded, &policy) != nil {
			t.Fatal("invalid recovery policy")
		}
		bucket := f.cfg.Binding.OriginalBucket
		if kind == "PROCESSED" {
			bucket = f.cfg.Binding.ProcessedBucket
		}
		fenced, blocksProtection := false, false
		for _, statement := range policy.Statement {
			if statement.Effect != "Deny" || statement.Principal != "*" || statement.Resource != "arn:aws:s3:::"+bucket+"/*" {
				t.Fatal("recovery deny policy granted access or escaped its bucket", statement)
			}
			if statement.Sid == "DenyOrdinaryWritersDuringRecovery" {
				fenced = reflect.DeepEqual(statement.Action, []string{"s3:PutObject", "s3:DeleteObjectVersion"}) && statement.Condition["ArnNotEquals"]["aws:PrincipalArn"] == photoTestRecoveryRole
			}
			if statement.Sid == "DenyRecoveryProtectionChanges" {
				blocksProtection = reflect.DeepEqual(statement.Action, []string{"s3:PutObjectRetention", "s3:PutObjectLegalHold"}) && statement.Condition["ArnEquals"]["aws:PrincipalArn"] == photoTestRecoveryRole
			}
		}
		if !fenced || !blocksProtection {
			t.Fatal("recovery failed to fence ordinary writers or protection changes", kind)
		}
	}
}

func TestPhotoBundleRecoveryKeepsOrdinaryPoliciesAndBindingsSeparate(t *testing.T) {
	f := newPhotoRecoveryFixture(t)
	before, _ := f.cfg.Binding.Fingerprint()
	policy, err := PhotoBundleRecoveryPolicyFingerprint(f.cfg)
	if err != nil || !validSignaturePurgeDigest(policy) || policy == before {
		t.Fatal("recovery policy was not separately bound", err)
	}
	changed := f.cfg
	changed.RecoveryRoleARN += "-other"
	after, _ := changed.Binding.Fingerprint()
	other, err := PhotoBundleRecoveryPolicyFingerprint(changed)
	if err != nil || after != before || other == policy {
		t.Fatal("recovery policy changed the v1 descriptor or failed to bind its role", err)
	}
	if _, err := NewS3DeliveryPhotoRestoreVerifier(t.Context(), f.base, f.cfg.Binding, photoTestRecoveryRead, bytes.Repeat([]byte{9}, 32), func() time.Time { return f.wire.now }); !errors.Is(err, ErrPrivateUploadWriteFenceRequired) {
		t.Fatal("ordinary verifier silently accepted recovery bucket policies", err)
	}
	legacy, _ := DeliveryPhotoBucketPolicies(f.cfg.Binding)
	f.wire.photoS3Wire.policies = legacy
	if _, err := f.newBroker(t, f.cfg); !errors.Is(err, ErrPrivateUploadWriteFenceRequired) {
		t.Fatal("ordinary bucket policies were accepted as writer fences", err)
	}
	for _, role := range []string{"", f.cfg.Binding.UploadRoleARN, f.cfg.Binding.ProcessorRoleARN, f.cfg.Binding.ErasureRoleARN, "arn:aws:iam::999999999999:role/foreign"} {
		cfg := f.cfg
		cfg.RecoveryRoleARN = role
		if _, err := DeliveryPhotoRecoveryBucketPolicies(cfg); !errors.Is(err, ErrInvalidRequest) {
			t.Fatal("invalid recovery role accepted", role, err)
		}
	}
	changed = f.cfg
	changed.RecoveryWritersFenced = false
	if _, err := DeliveryPhotoRecoveryBucketPolicies(changed); !errors.Is(err, ErrInvalidRequest) {
		t.Fatal("unfenced recovery policy accepted", err)
	}
}

func TestPhotoBundleRecoverySessionPolicyCannotWidenExactKeysAndVersions(t *testing.T) {
	f := newPhotoRecoveryFixture(t)
	b := f.cfg.Binding
	original := f.wire.buckets[b.OriginalBucket]
	policy, session, err := photoRecoverySessionPolicy(b, b.OriginalBucket, original.key, original.anchorVersion, "")
	if err != nil || session != "planext4u-photo-recovery-delete" {
		t.Fatal(err)
	}
	var parsed struct {
		Statement []signatureRecoveryPolicyStatement
	}
	if json.Unmarshal([]byte(policy), &parsed) != nil || len(parsed.Statement) != 1 || !reflect.DeepEqual(parsed.Statement[0].Condition, map[string]map[string]string{"StringEquals": {"s3:VersionId": original.anchorVersion}}) {
		t.Fatal("delete grant lost exact version condition")
	}
	for _, change := range []struct{ bucket, key, version, etag string }{
		{b.ProcessedBucket, original.key, original.anchorVersion, ""}, {b.OriginalBucket, original.key + "/extra", original.anchorVersion, ""},
		{b.OriginalBucket, strings.Replace(original.key, b.TenantID.String(), uuid.NewString(), 1), original.anchorVersion, ""},
		{b.OriginalBucket, original.key, "*", ""}, {b.OriginalBucket, original.key, "version?wildcard", ""},
		{b.OriginalBucket, original.key, original.anchorVersion, `W/"weak"`}, {"unbound-bucket", original.key, original.anchorVersion, ""},
	} {
		if _, _, err := photoRecoverySessionPolicy(b, change.bucket, change.key, change.version, change.etag); !errors.Is(err, ErrInvalidRequest) {
			t.Fatal("unsafe session scope accepted", change, err)
		}
	}
}

func TestPhotoBundleRecoveryRejectsChangedOwnerAndReceiptAuthority(t *testing.T) {
	for _, fault := range []string{"restore", "foreign", "task", "ready-asset", "wrong-revision", "missing-ready-time", "object-key", "original-checksum", "original-size", "old-policy", "same-approval", "changed-anchor", "future-approval", "retention-cutoff", "missing-fence", "zero-clock"} {
		t.Run(fault, func(t *testing.T) {
			f := newPhotoRecoveryFixture(t)
			switch fault {
			case "restore":
				f.auth.Pin.RestoreID = uuid.NewString()
			case "foreign":
				f.auth.Pin.Scope.Country = "NG"
			case "task":
				f.auth.Asset.ResourceID = uuid.NewString()
			case "ready-asset":
				f.auth.Asset.State = StateReady
			case "wrong-revision":
				f.auth.Asset.Version = 3
			case "missing-ready-time":
				f.auth.Asset.ReadyAt = nil
			case "object-key":
				f.auth.Asset.ObjectKey += "/other"
			case "original-checksum":
				f.auth.OriginalMetadata.SHA256 = strings.Repeat("f", 64)
			case "original-size":
				f.auth.OriginalMetadata.SizeBytes++
			case "old-policy":
				f.auth.Pending.Pending.PolicyRevision = f.auth.OriginalPending.Pending.PolicyRevision
			case "same-approval":
				f.auth.Pending.Pending.ApprovalChangeID = f.auth.OriginalPending.Pending.ApprovalChangeID
			case "changed-anchor":
				f.auth.OriginalPending.Pending.Anchor.PhotoBundle.DerivedVersionID = "different-derived-version"
			case "future-approval":
				f.auth.Pending.Pending.AuthorizedAt = f.wire.now.Add(time.Hour)
			case "retention-cutoff":
				f.auth.Cutoff = f.auth.Pending.Pending.Anchor.LastRetainedAt.Add(-time.Hour)
			case "missing-fence":
				f.auth.CheckExclusive = nil
			case "zero-clock":
				f.wire.now = time.Time{}
			}
			// Recompute receipt hashes so these cases exercise authority and
			// cohort checks rather than merely malformed JSON commitments.
			for _, receipt := range []*mediaerasurejournal.PendingReceipt{&f.auth.OriginalPending, &f.auth.Pending} {
				raw, err := json.Marshal(receipt.Pending)
				if err != nil {
					t.Fatal(err)
				}
				sum := sha256.Sum256(raw)
				receipt.SHA256 = hex.EncodeToString(sum[:])
				if !receipt.Valid() {
					t.Fatal("authority fault fixture accidentally invalidated its receipt")
				}
			}
			f.request.OriginalPendingSHA256, f.request.PendingSHA256 = f.auth.OriginalPending.SHA256, f.auth.Pending.SHA256
			if proof, err := f.broker.RecoverPhotoBundle(t.Context(), f.request); err == nil || proof != "" || f.wire.puts != 0 || len(f.wire.deletes) != 0 || len(f.wire.policies) != 0 {
				t.Fatal("changed authority acquired a mutation session or effect", proof, err)
			}
		})
	}
}
