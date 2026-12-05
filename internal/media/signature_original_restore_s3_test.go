package media

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

func (fixture *signaturePurgeWire) newRestoreVerifier(t *testing.T) *S3SignatureOriginalRestoreVerifier {
	t.Helper()
	fixture.restoreRole = "arn:aws:iam::" + fixture.cfg.Binding.AccountID + ":role/signature-restore-read"
	verifier, err := NewS3SignatureOriginalRestoreVerifier(t.Context(), aws.Config{Region: fixture.cfg.Binding.Region,
		Credentials: credentials.NewStaticCredentialsProvider(syntheticSignatureBaseKey, "synthetic-bootstrap-secret", ""),
		HTTPClient:  &http.Client{Transport: fixture}}, fixture.cfg, fixture.restoreRole, []byte(strings.Repeat("s", 32)),
		func() time.Time { return fixture.now })
	if err != nil {
		t.Fatal(err)
	}
	return verifier
}

func TestS3SignatureOriginalRestoreRequiresTheExactRetainedBarrier(t *testing.T) {
	fixture, journal, pending := signaturePurgeFixture(t)
	fixture.neighbor = true
	purger, err := fixture.newPurger(t, journal)
	if err != nil {
		t.Fatal(err)
	}
	lookup := pending.Pending.Lookup()
	proof, err := purger.PurgeSignatureOriginal(t.Context(), fixture.base.asset, lookup, pending.SHA256, fixture.now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := journal.AppendVerified(t.Context(), mediaerasurejournal.Verified{Lookup: lookup, PendingSHA256: pending.SHA256,
		ObservedAt: fixture.now, ProofSHA256: proof}); err != nil {
		t.Fatal(err)
	}
	status, err := journal.Read(t.Context(), lookup)
	if err != nil {
		t.Fatal(err)
	}
	verifier := fixture.newRestoreVerifier(t)
	fresh, observed, err := verifier.VerifySignatureOriginalRestore(t.Context(), status)
	if err != nil || !validSignaturePurgeDigest(fresh) || fresh == proof || !observed.Equal(fixture.now) {
		t.Fatalf("fresh read-only barrier verification failed: %v", err)
	}
	fixture.now = fixture.now.Add(time.Second)
	if retry, at, err := verifier.VerifySignatureOriginalRestore(t.Context(), status); err != nil || retry != fresh || !at.After(observed) {
		t.Fatalf("fresh observation changed the immutable verification digest: %v", err)
	}
	prior := append([]ObjectVersionEntry(nil), fixture.versions...)
	fixture.versions = append(fixture.versions, ObjectVersionEntry{VersionID: "restored-older-content", LastModified: fixture.now.Add(-time.Hour)})
	if got, _, err := verifier.VerifySignatureOriginalRestore(t.Context(), status); err == nil || got != "" {
		t.Fatal("restored payload versions passed read-only verification")
	}
	fixture.recreatedBarrierID = "recreated-empty-barrier-version"
	fixture.current = fixture.recreatedBarrierID
	fixture.versions = []ObjectVersionEntry{{VersionID: fixture.current, LastModified: fixture.now}}
	if got, _, err := verifier.VerifySignatureOriginalRestore(t.Context(), status); !errors.Is(err, ErrVersionPurgeBlocked) || got != "" {
		t.Fatal("equivalent recreated barrier passed as the original version", err)
	}
	fixture.current = syntheticSignatureBarrierID
	fixture.versions = prior
	fixture.truncate = true
	if got, _, err := verifier.VerifySignatureOriginalRestore(t.Context(), status); err == nil || got != "" {
		t.Fatal("incomplete version inventory passed restore verification")
	}
	if fixture.puts != 1 || len(fixture.deletes) != 3 || strings.Join(fixture.sts, ",") != "AssumeRole,GetCallerIdentity,AssumeRole,GetCallerIdentity" {
		t.Fatal("restore verification changed provider state or skipped its separate role")
	}
}

func TestS3SignatureOriginalRestoreRecoversPendingAfterLostReceipt(t *testing.T) {
	fixture, journal, pending := signaturePurgeFixture(t)
	fixture.neighbor = true
	purger, err := fixture.newPurger(t, journal)
	if err != nil {
		t.Fatal(err)
	}
	lookup := pending.Pending.Lookup()
	proof, err := purger.PurgeSignatureOriginal(t.Context(), fixture.base.asset, lookup, pending.SHA256, fixture.now)
	if err != nil {
		t.Fatal(err)
	}
	// The worker lost its response before durably appending VERIFIED.
	verifier := fixture.newRestoreVerifier(t)
	fixture.now = fixture.now.Add(time.Minute)
	verified, err := verifier.VerifyPendingSignatureOriginalRestore(t.Context(), pending)
	if err != nil || verified.Lookup != lookup || verified.PendingSHA256 != pending.SHA256 ||
		verified.ProofSHA256 != proof || !verified.ObservedAt.Equal(fixture.now) {
		t.Fatalf("recovery failed to reconstruct the exact provider proof: %v", err)
	}
	status, err := journal.Read(t.Context(), lookup)
	if err != nil || status.Pending != pending || status.Verified != nil {
		t.Fatalf("read-only recovery changed the journal: %v", err)
	}

	if _, err := journal.AppendVerified(t.Context(), verified); err != nil {
		t.Fatal(err)
	}
	status, err = journal.Read(t.Context(), lookup)
	if err != nil {
		t.Fatal(err)
	}
	if fresh, at, err := verifier.VerifySignatureOriginalRestore(t.Context(), status); err != nil || fresh == "" || fresh == proof || !at.Equal(fixture.now) {
		t.Fatalf("fresh successor restore observation failed: %v", err)
	}
	if fixture.puts != 1 || len(fixture.deletes) != 3 {
		t.Fatal("recovery performed an additional provider write")
	}
}

func TestS3SignatureOriginalRestoreBlocksPendingWithoutSoleAuthenticatedBarrier(t *testing.T) {
	fixture, journal, pending := signaturePurgeFixture(t)
	anchorSHA, err := mediaerasurejournal.AnchorDigest(pending.Pending.Anchor)
	if err != nil {
		t.Fatal(err)
	}
	seal := signatureBarrierSeal([]byte(strings.Repeat("s", 32)), fixture.cfg.Binding.Bucket, fixture.base.asset.ObjectKey, anchorSHA)
	verifier := fixture.newRestoreVerifier(t)
	barrier := ObjectVersionEntry{VersionID: syntheticSignatureBarrierID, LastModified: fixture.now}
	original := fixture.versions[0]
	marker := ObjectVersionEntry{VersionID: "restored-marker", DeleteMarker: true, LastModified: fixture.now}
	wrongScope := pending.Pending
	wrongScope.Anchor.Scope.NamespaceID = uuid.NewString()
	// Use an independent valid receipt with the wrong bound namespace.
	_, otherJournal, _ := signaturePurgeFixture(t)
	wrongScopeReceipt, err := otherJournal.AppendPending(t.Context(), wrongScope)
	if err != nil {
		t.Fatal(err)
	}
	changedPending := pending
	changedPending.Pending.PolicyRevision++
	for _, tc := range []struct {
		name      string
		versions  []ObjectVersionEntry
		current   string
		seal      string
		truncated bool
		receipt   mediaerasurejournal.PendingReceipt
	}{
		{name: "current original", versions: []ObjectVersionEntry{original}, current: original.VersionID, receipt: pending},
		{name: "missing barrier", current: barrier.VersionID, receipt: pending},
		{name: "original remains behind barrier", versions: []ObjectVersionEntry{barrier, original}, current: barrier.VersionID, seal: seal, receipt: pending},
		{name: "marker remains behind barrier", versions: []ObjectVersionEntry{barrier, marker}, current: barrier.VersionID, seal: seal, receipt: pending},
		{name: "wrong seal", versions: []ObjectVersionEntry{barrier}, current: barrier.VersionID, seal: strings.Repeat("a", 64), receipt: pending},
		{name: "incomplete list", versions: []ObjectVersionEntry{barrier}, current: barrier.VersionID, seal: seal, truncated: true, receipt: pending},
		{name: "edited pending", versions: []ObjectVersionEntry{barrier}, current: barrier.VersionID, seal: seal, receipt: changedPending},
		{name: "wrong namespace", versions: []ObjectVersionEntry{barrier}, current: barrier.VersionID, seal: seal, receipt: wrongScopeReceipt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture.versions, fixture.current, fixture.seal, fixture.truncate = tc.versions, tc.current, tc.seal, tc.truncated
			if got, err := verifier.VerifyPendingSignatureOriginalRestore(t.Context(), tc.receipt); err == nil || got != (mediaerasurejournal.Verified{}) {
				t.Fatalf("unsafe pending receipt passed recovery: %v", err)
			}
		})
	}
	fixture.versions, fixture.current, fixture.seal, fixture.truncate = []ObjectVersionEntry{barrier}, barrier.VersionID, seal, false
	fixture.now = pending.Pending.AuthorizedAt.Add(-time.Second)
	if got, err := verifier.VerifyPendingSignatureOriginalRestore(t.Context(), pending); !errors.Is(err, ErrDependency) || got != (mediaerasurejournal.Verified{}) {
		t.Fatal("clock before authorization passed recovery", err)
	}
	status, err := journal.Read(t.Context(), pending.Pending.Lookup())
	if err != nil || status.Verified != nil || fixture.puts != 0 || len(fixture.deletes) != 0 {
		t.Fatalf("a blocked observation changed state: %v", err)
	}
}
