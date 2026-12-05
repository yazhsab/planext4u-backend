package media

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

const (
	syntheticRecoveryRole = "arn:aws:iam::123456789012:role/signature-recovery"
	syntheticRecoveryRead = "arn:aws:iam::123456789012:role/signature-recovery-observer"
)

type signatureRecoveryAuthorityFunc func(context.Context, SignatureOriginalRecoveryRequest, func(context.Context, SignatureOriginalRecoveryAuthorization) error) error

func (f signatureRecoveryAuthorityFunc) WithExclusiveRecovery(ctx context.Context, req SignatureOriginalRecoveryRequest,
	action func(context.Context, SignatureOriginalRecoveryAuthorization) error) error {
	return f(ctx, req, action)
}

type signatureRecoveryWire struct {
	*signaturePurgeWire
	policies      []signatureRecoveryPolicyStatement
	issued        map[string]string
	onIssue       func(string)
	wrongIdentity string
}

func (wire *signatureRecoveryWire) RoundTrip(request *http.Request) (*http.Response, error) {
	t := wire.base.t
	t.Helper()
	if request.URL.Host == "sts."+wire.cfg.Binding.Region+".amazonaws.com" {
		return wire.recoverySTS(request)
	}
	want := "READ"
	switch request.Method {
	case http.MethodPut:
		want = "PUT"
		if request.Header.Get("Content-Type") != barrierContentType || request.Header.Get("If-None-Match") != "" ||
			!strings.Contains(request.Header.Get("Authorization"), "x-amz-checksum-sha256") ||
			!strings.Contains(request.Header.Get("Authorization"), "if-match") {
			t.Fatal("barrier bytes or conditional headers were not signed")
		}
	case http.MethodDelete:
		want = "DELETE"
	case http.MethodGet, http.MethodHead:
		if request.Method == http.MethodGet && request.URL.Path != "/" && !request.URL.Query().Has("retention") && !request.URL.Query().Has("legal-hold") {
			t.Fatal("recovery read an object body")
		}
	default:
		t.Fatal("unexpected recovery operation", request.Method)
	}
	auth := request.Header.Get("Authorization")
	if !strings.Contains(auth, "Credential=SYNTHETIC_RECOVERY_"+want+"/") {
		t.Fatal("storage operation used the wrong exact phase session", request.Method)
	}
	forBase := request.Clone(request.Context())
	forBase.Header.Set("Authorization", strings.Replace(auth, "SYNTHETIC_RECOVERY_"+want, syntheticSignatureWorkerKey, 1))
	return wire.signaturePurgeWire.RoundTrip(forBase)
}

func (wire *signatureRecoveryWire) recoverySTS(request *http.Request) (*http.Response, error) {
	t := wire.base.t
	t.Helper()
	body, err := io.ReadAll(request.Body)
	values, parseErr := url.ParseQuery(string(body))
	if err != nil || parseErr != nil || request.Method != http.MethodPost || request.URL.Scheme != "https" {
		t.Fatal("invalid regional STS request")
	}
	auth := request.Header.Get("Authorization")
	account := wire.cfg.Binding.AccountID
	switch values.Get("Action") {
	case "AssumeRole":
		if !strings.Contains(auth, "Credential="+syntheticSignatureBaseKey+"/") {
			t.Fatal("a session attempted to assume a second role")
		}
		role, session, policy := values.Get("RoleArn"), values.Get("RoleSessionName"), values.Get("Policy")
		phase := "READ"
		switch session {
		case signatureRestoreRoleSession:
			if role != syntheticRecoveryRead || policy != "" {
				t.Fatal("unexpected read-only role or session policy")
			}
		case "planext4u-signature-recovery-put", "planext4u-signature-recovery-delete":
			if role != syntheticRecoveryRole || values.Get("DurationSeconds") != "900" {
				t.Fatal("wrong dedicated mutation role or duration")
			}
			var parsed struct {
				Statement []signatureRecoveryPolicyStatement
			}
			if json.Unmarshal([]byte(policy), &parsed) != nil || len(parsed.Statement) != 1 {
				t.Fatal("mutation session did not carry exactly one scoped policy statement")
			}
			wire.policies = append(wire.policies, parsed.Statement[0])
			phase = strings.ToUpper(session[strings.LastIndex(session, "-")+1:])
			if wire.onIssue != nil {
				wire.onIssue(phase)
			}
		default:
			t.Fatal("unexpected role session")
		}
		access := "SYNTHETIC_RECOVERY_" + phase
		wire.issued[access] = "arn:aws:sts::" + account + ":assumed-role/" + role[strings.LastIndex(role, "/")+1:] + "/" + session
		return signaturePurgeReply(request, http.StatusOK, "<AssumeRoleResponse><AssumeRoleResult><Credentials><AccessKeyId>"+access+
			"</AccessKeyId><SecretAccessKey>synthetic-secret</SecretAccessKey><SessionToken>synthetic-assumed-session</SessionToken><Expiration>"+
			time.Now().Add(15*time.Minute).UTC().Format(time.RFC3339)+"</Expiration></Credentials></AssumeRoleResult></AssumeRoleResponse>"), nil
	case "GetCallerIdentity":
		for key, arn := range wire.issued {
			if !strings.Contains(auth, "Credential="+key+"/") {
				continue
			}
			if key == "SYNTHETIC_RECOVERY_"+wire.wrongIdentity {
				arn = "arn:aws:sts::" + account + ":assumed-role/unrelated/synthetic"
			}
			return signaturePurgeReply(request, http.StatusOK, "<GetCallerIdentityResponse><GetCallerIdentityResult><Account>"+account+
				"</Account><Arn>"+arn+"</Arn></GetCallerIdentityResult></GetCallerIdentityResponse>"), nil
		}
	}
	t.Fatal("unexpected STS action or credentials")
	return nil, nil
}

type signatureRecoveryFixture struct {
	wire       *signatureRecoveryWire
	broker     *S3SignatureOriginalRecoveryBroker
	request    SignatureOriginalRecoveryRequest
	auth       SignatureOriginalRecoveryAuthorization
	base       aws.Config
	policy     string
	legacy     string
	authorized bool
	fenced     bool
}

func newSignatureRecoveryFixture(t *testing.T) *signatureRecoveryFixture {
	t.Helper()
	purge, journal, prior := signaturePurgeFixture(t)
	purge.versions = purge.versions[:1]
	purge.now = purge.now.Add(2 * time.Second)
	reapproval := prior.Pending
	reapproval.ApprovalChangeID = "change-" + strings.Repeat("b", 64)
	reapproval.PolicyRevision++
	reapproval.AuthorizedAt = purge.now
	reapproval.EvidenceID = uuid.NewString()
	pending, err := journal.AppendPending(t.Context(), reapproval)
	if err != nil {
		t.Fatal(err)
	}
	wire := &signatureRecoveryWire{signaturePurgeWire: purge, issued: map[string]string{}}
	legacy := wire.base.policy
	wire.cfg.RecoveryRoleARN = syntheticRecoveryRole
	wire.cfg.RecoveryWritersFenced = true
	policy, err := signatureOriginalBucketPolicy(wire.cfg)
	if err != nil {
		t.Fatal(err)
	}
	wire.base.policy = string(policy)
	request := SignatureOriginalRecoveryRequest{RestoreID: uuid.NewString(), OriginalPendingSHA256: prior.SHA256, PendingSHA256: pending.SHA256}
	a := pending.Pending.Anchor
	f := &signatureRecoveryFixture{wire: wire, request: request, policy: string(policy), legacy: legacy, authorized: true, fenced: true,
		base: aws.Config{Region: wire.cfg.Binding.Region, HTTPClient: &http.Client{Transport: wire},
			Credentials: credentials.NewStaticCredentialsProvider(syntheticSignatureBaseKey, "synthetic-bootstrap-secret", "")}}
	f.auth = SignatureOriginalRecoveryAuthorization{
		Pin: mediaerasurejournal.RestorePin{
			RestoreID: request.RestoreID, JournalID: journal.JournalID(), JournalSHA256: strings.Repeat("d", 64),
			Scope: mediaerasurejournal.RestoreScope{TenantID: a.Scope.TenantID, Country: a.Scope.Country,
				NamespaceID: a.Scope.NamespaceID, NamespaceSHA256: a.NamespaceSHA256},
			Checkpoint: mediaerasurejournal.CheckpointRef{Generation: 2, SHA256: strings.Repeat("e", 64)},
		}, OriginalPending: prior, Pending: pending, Cutoff: wire.now.Add(-time.Hour),
		CheckExclusive: func(context.Context) error {
			if !f.fenced {
				return ErrPrivateUploadWriteFenceRequired
			}
			return nil
		},
	}
	f.broker, err = f.newBroker(t, wire.cfg, syntheticRecoveryRead)
	if err != nil || len(wire.issued) != 1 || len(wire.policies) != 0 {
		t.Fatalf("startup did not stay within read-only scope: %v", err)
	}
	return f
}

func (f *signatureRecoveryFixture) newBroker(t *testing.T, cfg S3SignatureOriginalConfig, read string) (*S3SignatureOriginalRecoveryBroker, error) {
	t.Helper()
	authority := signatureRecoveryAuthorityFunc(func(ctx context.Context, got SignatureOriginalRecoveryRequest,
		action func(context.Context, SignatureOriginalRecoveryAuthorization) error) error {
		if !f.authorized || got != f.request {
			return ErrVersionPurgeBlocked
		}
		return action(ctx, f.auth)
	})
	return NewS3SignatureOriginalRecoveryBroker(t.Context(), f.base, cfg, read, []byte(strings.Repeat("s", 32)), authority,
		func() time.Time { return f.wire.now })
}

func TestS3SignatureOriginalRecoveryUsesExactScopedSessions(t *testing.T) {
	f := newSignatureRecoveryFixture(t)
	f.wire.neighbor = true
	proof, err := f.broker.RecoverSignatureOriginal(t.Context(), f.request)
	anchor := f.auth.Pending.Pending.Anchor
	anchorSHA, _ := mediaerasurejournal.AnchorDigest(anchor)
	if err != nil || proof != signaturePurgeProof(anchorSHA, f.request.PendingSHA256, syntheticSignatureBarrierID) ||
		f.wire.puts != 1 || len(f.wire.versions) != 1 || f.wire.current != syntheticSignatureBarrierID ||
		!reflect.DeepEqual(f.wire.deletes, []string{anchor.ProviderVersionID}) {
		t.Fatalf("exact synthetic AWS recovery failed: %v", err)
	}
	resource := "arn:aws:s3:::" + f.wire.cfg.Binding.Bucket + "/" + f.wire.base.asset.ObjectKey
	want := []signatureRecoveryPolicyStatement{
		{Effect: "Allow", Action: "s3:PutObject", Resource: resource,
			Condition: map[string]map[string]string{"StringEquals": {"s3:if-match": `"anchored-etag"`}}},
		{Effect: "Allow", Action: "s3:DeleteObjectVersion", Resource: resource,
			Condition: map[string]map[string]string{"StringEquals": {"s3:VersionId": anchor.ProviderVersionID}}},
	}
	if !reflect.DeepEqual(f.wire.policies, want) {
		t.Fatal("session policy escaped the exact key, original version or phase")
	}
	if again, err := f.broker.RecoverSignatureOriginal(t.Context(), f.request); err != nil || again != proof || len(f.wire.policies) != 2 ||
		f.wire.puts != 1 || len(f.wire.deletes) != 1 {
		t.Fatalf("exact retry attempted another mutation: %v", err)
	}
	verified, err := f.broker.reader.VerifyPendingSignatureOriginalRestore(t.Context(), f.auth.Pending)
	if err != nil || verified.ProofSHA256 != proof || verified.PendingSHA256 != f.request.PendingSHA256 {
		t.Fatalf("read-only restore verifier could not confirm exact recovery output: %v", err)
	}
}

func (f *signatureRecoveryFixture) amendPending(t *testing.T, change func(*mediaerasurejournal.Pending)) {
	t.Helper()
	change(&f.auth.Pending.Pending)
	encoded, err := json.Marshal(f.auth.Pending.Pending)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(encoded)
	f.auth.Pending.SHA256 = hex.EncodeToString(digest[:])
	f.request.PendingSHA256 = f.auth.Pending.SHA256
	if !f.auth.Pending.Valid() {
		t.Fatal("malicious fixture did not construct a structurally valid receipt")
	}
}

func TestS3SignatureOriginalRecoveryRequiresFreshExactReapproval(t *testing.T) {
	for label, change := range map[string]func(*signatureRecoveryFixture, *mediaerasurejournal.Pending){
		"changed anchor": func(_ *signatureRecoveryFixture, pending *mediaerasurejournal.Pending) {
			pending.Anchor.ProviderVersionID = "different-original-version"
		},
		"reused approval": func(f *signatureRecoveryFixture, pending *mediaerasurejournal.Pending) {
			pending.ApprovalChangeID = f.auth.OriginalPending.Pending.ApprovalChangeID
		},
		"same policy revision": func(f *signatureRecoveryFixture, pending *mediaerasurejournal.Pending) {
			pending.PolicyRevision = f.auth.OriginalPending.Pending.PolicyRevision
		},
		"stale authorization": func(f *signatureRecoveryFixture, pending *mediaerasurejournal.Pending) {
			pending.AuthorizedAt = f.auth.OriginalPending.Pending.AuthorizedAt
		},
		"future authorization": func(f *signatureRecoveryFixture, pending *mediaerasurejournal.Pending) {
			pending.AuthorizedAt = f.wire.now.Add(time.Minute)
		},
	} {
		t.Run(label, func(t *testing.T) {
			f := newSignatureRecoveryFixture(t)
			f.amendPending(t, func(pending *mediaerasurejournal.Pending) { change(f, pending) })
			if proof, err := f.broker.RecoverSignatureOriginal(t.Context(), f.request); err == nil || proof != "" || len(f.wire.policies) != 0 {
				t.Fatalf("invalid reapproval reached a mutation session: %v", err)
			}
		})
	}
}

func TestS3SignatureOriginalRecoveryRejectsUnsafeProviderState(t *testing.T) {
	for label, modify := range map[string]func(*signatureRecoveryFixture){
		"authority absent":    func(f *signatureRecoveryFixture) { f.authorized = false },
		"fence absent":        func(f *signatureRecoveryFixture) { f.auth.CheckExclusive = nil },
		"wrong exact receipt": func(f *signatureRecoveryFixture) { f.request.PendingSHA256 = strings.Repeat("1", 64) },
		"wrong original receipt": func(f *signatureRecoveryFixture) {
			f.request.OriginalPendingSHA256 = strings.Repeat("1", 64)
		},
		"wrong incident":  func(f *signatureRecoveryFixture) { f.auth.Pin.RestoreID = uuid.NewString() },
		"wrong namespace": func(f *signatureRecoveryFixture) { f.auth.Pin.Scope.NamespaceSHA256 = strings.Repeat("2", 64) },
		"path escape":     func(f *signatureRecoveryFixture) { f.request.RestoreID = "../other" },
		"checksum changed": func(f *signatureRecoveryFixture) {
			f.wire.base.head.Set("X-Amz-Checksum-Sha256", base64.StdEncoding.EncodeToString(make([]byte, sha256.Size)))
		},
		"unverified checksum type": func(f *signatureRecoveryFixture) { f.wire.base.head.Set("X-Amz-Checksum-Type", "COMPOSITE") },
		"wrong version same ETag": func(f *signatureRecoveryFixture) {
			other := "same-etag-different-version"
			f.wire.current, f.wire.versions[0].VersionID = other, other
			f.wire.base.head.Set("X-Amz-Version-Id", other)
		},
		"foreign historical version": func(f *signatureRecoveryFixture) {
			f.wire.versions = append(f.wire.versions, ObjectVersionEntry{VersionID: "extra", LastModified: f.wire.now.Add(-24 * time.Hour)})
		},
		"delete marker": func(f *signatureRecoveryFixture) {
			f.wire.versions = append(f.wire.versions, ObjectVersionEntry{VersionID: "marker", DeleteMarker: true, LastModified: f.wire.now.Add(-24 * time.Hour)})
		},
		"listing incomplete": func(f *signatureRecoveryFixture) { f.wire.truncate = true },
		"retained original": func(f *signatureRecoveryFixture) {
			f.wire.lockedBucket, f.wire.retainedVersion = true, f.auth.Pending.Pending.Anchor.ProviderVersionID
		},
		"held original": func(f *signatureRecoveryFixture) {
			f.wire.lockedBucket, f.wire.heldVersion = true, f.auth.Pending.Pending.Anchor.ProviderVersionID
		},
		"current policy downgrade": func(f *signatureRecoveryFixture) { f.wire.base.policy = f.legacy },
		"stricter authorized cutoff": func(f *signatureRecoveryFixture) {
			f.auth.Cutoff = f.auth.Pending.Pending.Anchor.LastRetainedAt.Add(-time.Second)
		},
	} {
		t.Run(label, func(t *testing.T) {
			f := newSignatureRecoveryFixture(t)
			modify(f)
			if proof, err := f.broker.RecoverSignatureOriginal(t.Context(), f.request); err == nil || proof != "" ||
				f.wire.puts != 0 || len(f.wire.deletes) != 0 || len(f.wire.policies) != 0 {
				t.Fatalf("unsafe recovery crossed a provider mutation boundary: %v", err)
			}
		})
	}
}

func TestS3SignatureOriginalRecoveryRechecksAfterRoleAssumption(t *testing.T) {
	for label, tc := range map[string]struct {
		phase string
		alter func(*signatureRecoveryFixture)
	}{
		"policy downgrade after PUT role": {"PUT", func(f *signatureRecoveryFixture) { f.wire.base.policy = f.legacy }},
		"same ETag late version": {"PUT", func(f *signatureRecoveryFixture) {
			other := "late-identical-etag-version"
			f.wire.current, f.wire.versions[0].VersionID = other, other
			f.wire.base.head.Set("X-Amz-Version-Id", other)
		}},
		"unverified PUT role":            {"PUT", func(f *signatureRecoveryFixture) { f.wire.wrongIdentity = "PUT" }},
		"fence revoked before PUT":       {"PUT", func(f *signatureRecoveryFixture) { f.fenced = false }},
		"fence revoked before DELETE":    {"DELETE", func(f *signatureRecoveryFixture) { f.fenced = false }},
		"policy downgrade before DELETE": {"DELETE", func(f *signatureRecoveryFixture) { f.wire.base.policy = f.legacy }},
		"hold added before DELETE": {"DELETE", func(f *signatureRecoveryFixture) {
			f.wire.lockedBucket, f.wire.heldVersion = true, f.auth.Pending.Pending.Anchor.ProviderVersionID
		}},
	} {
		t.Run(label, func(t *testing.T) {
			f := newSignatureRecoveryFixture(t)
			f.wire.onIssue = func(phase string) {
				if phase == tc.phase {
					tc.alter(f)
				}
			}
			wantPuts := 0
			if tc.phase == "DELETE" {
				wantPuts = 1
			}
			if proof, err := f.broker.RecoverSignatureOriginal(t.Context(), f.request); err == nil || proof != "" ||
				f.wire.puts != wantPuts || len(f.wire.deletes) != 0 {
				t.Fatalf("provider mutation used stale scope or authority: %v", err)
			}
		})
	}
}

func TestS3SignatureOriginalRecoveryAmbiguousMutations(t *testing.T) {
	t.Run("late version after barrier", func(t *testing.T) {
		f := newSignatureRecoveryFixture(t)
		f.wire.addAfterBarrier = true
		if proof, err := f.broker.RecoverSignatureOriginal(t.Context(), f.request); err == nil || proof != "" ||
			f.wire.puts != 1 || len(f.wire.deletes) != 0 || len(f.wire.policies) != 1 {
			t.Fatalf("extra post-barrier version allowed delete: %v", err)
		}
	})
	for _, phase := range []string{"PUT", "DELETE"} {
		t.Run(phase+" response lost", func(t *testing.T) {
			f := newSignatureRecoveryFixture(t)
			if phase == "PUT" {
				f.wire.loseBarrierAck = true
			} else {
				f.wire.loseDeleteAck = f.auth.Pending.Pending.Anchor.ProviderVersionID
			}
			if proof, err := f.broker.RecoverSignatureOriginal(t.Context(), f.request); err == nil || proof != "" ||
				(phase == "PUT" && len(f.wire.deletes) != 0) {
				t.Fatal("ambiguous mutation returned proof or crossed next phase")
			}
			if proof, err := f.broker.RecoverSignatureOriginal(t.Context(), f.request); err != nil || proof == "" ||
				f.wire.puts != 1 || len(f.wire.deletes) != 1 || len(f.wire.policies) != 2 {
				t.Fatalf("safe exact retry did not converge: %v", err)
			}
		})
	}
}

func TestS3SignatureOriginalRecoveryPolicyExplicitAndShared(t *testing.T) {
	f := newSignatureRecoveryFixture(t)
	cfg := f.wire.cfg
	legacyCfg := cfg
	legacyCfg.RecoveryRoleARN = ""
	legacyCfg.RecoveryWritersFenced = false
	policy, err := signatureOriginalBucketPolicy(legacyCfg)
	if err != nil || string(policy) != f.legacy || strings.Contains(string(policy), "Recovery") {
		t.Fatal("recovery changed the default policy")
	}
	// Exact historical fixture bytes protect existing managed observers.
	digest := sha256.Sum256(policy)
	if hex.EncodeToString(digest[:]) != "700225d9238404d9378f9cf31167be887e44812753b2890cfe411e5db4da7d84" {
		t.Fatalf("unexpected legacy policy checksum %x", digest)
	}
	if f.policy == f.legacy || !strings.Contains(f.policy, syntheticRecoveryRole) ||
		!strings.Contains(f.policy, "RequireCurrentETagForRecovery") || !strings.Contains(f.policy, "DenyRecoveryProtectionChanges") {
		t.Fatal("explicit variant missed recovery-specific role constraints")
	}
	var bucketPolicy struct {
		Statement []struct {
			Sid       string
			Effect    string
			Principal string
			Action    []string
			Resource  string
			Condition json.RawMessage
		}
	}
	if err := json.Unmarshal([]byte(f.policy), &bucketPolicy); err != nil {
		t.Fatal(err)
	}
	fences := 0
	for _, fence := range bucketPolicy.Statement {
		if fence.Sid != "DenyOrdinaryWritersDuringRecovery" {
			continue
		}
		fences++
		var condition map[string]map[string]string
		if err := json.Unmarshal(fence.Condition, &condition); err != nil || fence.Effect != "Deny" || fence.Principal != "*" ||
			fence.Resource != "arn:aws:s3:::"+cfg.Binding.Bucket+"/*" ||
			!reflect.DeepEqual(fence.Action, []string{"s3:PutObject", "s3:DeleteObjectVersion"}) ||
			!reflect.DeepEqual(condition, map[string]map[string]string{"ArnNotEquals": {"aws:PrincipalArn": syntheticRecoveryRole}}) {
			t.Fatal("ordinary writers can bypass the configured recovery fence", err)
		}
	}
	if fences != 1 {
		t.Fatal("missing exact provider writer fence")
	}
	unfenced := cfg
	unfenced.RecoveryWritersFenced = false
	if _, err := f.newBroker(t, unfenced, syntheticRecoveryRead); !errors.Is(err, ErrInvalidRequest) {
		t.Fatal("a recovery role without the exclusive deny policy was accepted", err)
	}
	unfencedPolicy, err := signatureOriginalBucketPolicy(unfenced)
	if err != nil || strings.Contains(string(unfencedPolicy), "DenyOrdinaryWritersDuringRecovery") {
		t.Fatal("ordinary namespace configuration was not preserved", err)
	}
	f.wire.base.policy = string(unfencedPolicy)
	if _, err := f.newBroker(t, cfg, syntheticRecoveryRead); !errors.Is(err, ErrPrivateUploadWriteFenceRequired) {
		t.Fatal("broker accepted a provider configuration that still allows ordinary writers", err)
	}
	for _, invalid := range []string{"", cfg.UploadRoleARN, cfg.WorkerRoleARN, "arn:aws:iam::012345678901:role/foreign"} {
		bad := cfg
		bad.RecoveryRoleARN = invalid
		if _, err := f.newBroker(t, bad, syntheticRecoveryRead); !errors.Is(err, ErrInvalidRequest) {
			t.Fatal("missing, reused or foreign recovery role was accepted", err)
		}
	}
	if _, err := f.newBroker(t, cfg, cfg.RecoveryRoleARN); !errors.Is(err, ErrInvalidRequest) {
		t.Fatal("recovery mutation role was accepted as the reader", err)
	}
	if _, err := f.newBroker(t, cfg, cfg.UploadRoleARN); !errors.Is(err, ErrInvalidRequest) {
		t.Fatal("upload role was accepted as the reader", err)
	}
	f.wire.base.policy = f.legacy
	if _, err := f.newBroker(t, cfg, syntheticRecoveryRead); !errors.Is(err, ErrPrivateUploadWriteFenceRequired) {
		t.Fatal("legacy policy was accepted by an explicitly configured recovery broker", err)
	}
}
