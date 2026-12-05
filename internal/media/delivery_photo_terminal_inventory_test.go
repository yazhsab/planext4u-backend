//go:build linux || darwin

package media

import (
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestTerminalPhotoInventoryObservesBothKeysWithoutMutation(t *testing.T) {
	for _, fault := range []string{"empty-original", "latest-marker", "recorded-original", "held", "retained", "newer-than-cutoff",
		"other-path", "no-latest", "changed-between-reads", "writer-fence-lost", "historical-barrier"} {
		t.Run(fault, func(t *testing.T) {
			f := newPhotoRecoveryFixture(t)
			b := f.cfg.Binding
			cutoff := f.wire.now.Add(-time.Hour).UTC()
			root := f.auth.Asset
			r := TerminalPhotoEvidenceRequest{TenantID: b.TenantID, NamespaceID: b.GenerationID, AssetID: uuid.MustParse(root.ID),
				PolicyEvidenceID: uuid.New(), DescriptorSHA256: f.auth.Pin.Scope.NamespaceSHA256, CatalogSHA256: strings.Repeat("b", 64),
				PolicyRevision: 1, CutoffAt: cutoff, DrainSeconds: 1}
			e := TerminalPhotoEvidence{OwnerID: root.OwnerID, TaskID: root.ResourceID, State: StateExpired, Revision: 2,
				GrantSHA256: f.auth.OriginalMetadata.SHA256, GrantContentType: f.auth.OriginalMetadata.ContentType,
				GrantSizeBytes: f.auth.OriginalMetadata.SizeBytes, GrantCreatedAt: cutoff.Add(-2 * time.Hour),
				GrantExpiresAt: cutoff.Add(-time.Hour), ClosedAt: cutoff.Add(-time.Minute)}
			original, processed := f.wire.buckets[b.OriginalBucket], f.wire.buckets[b.ProcessedBucket]
			original.versions = []ObjectVersionEntry{{VersionID: original.current, LastModified: cutoff.Add(-time.Hour)}}
			processed.versions = []ObjectVersionEntry{{VersionID: processed.current, LastModified: cutoff.Add(-time.Minute)}}
			switch fault {
			case "empty-original":
				original.versions, original.current = nil, ""
			case "latest-marker":
				processed.current = "terminal-delete-marker"
				processed.versions = append(processed.versions, ObjectVersionEntry{VersionID: processed.current, DeleteMarker: true, LastModified: cutoff})
			case "recorded-original":
				at := e.GrantCreatedAt.Add(time.Second)
				e.Revision, e.OriginalVersionID, e.QueuedAt = 3, original.current, &at
			case "held":
				processed.hold = true
			case "retained":
				processed.retained = true
			case "newer-than-cutoff":
				processed.versions[0].LastModified = cutoff.Add(time.Second)
			case "other-path":
				key, _, _ := e.ObjectKeys(r)
				processed.extra = key + "/unexpected"
			case "no-latest":
				processed.current = "unknown-latest"
			case "changed-between-reads":
				f.wire.afterRead = func(req *http.Request) {
					if req.URL.Host == b.ProcessedBucket+".s3."+b.Region+".amazonaws.com" && req.URL.Query().Has("legal-hold") &&
						len(processed.versions) == 1 {
						processed.versions = append(processed.versions, ObjectVersionEntry{VersionID: "concurrent-marker", DeleteMarker: true, LastModified: cutoff})
					}
				}
			case "writer-fence-lost":
				f.wire.afterRead = func(req *http.Request) {
					if req.URL.Query().Has("legal-hold") {
						f.fenced = false
					}
				}
			case "historical-barrier":
				processed.current = "recreated-old-barrier"
				processed.versions[0].VersionID = processed.current
			}
			reader, err := NewS3TerminalPhotoInventoryReader(t.Context(), f.base, f.cfg, photoTestRecoveryRead, func() time.Time { return f.wire.now })
			if err != nil {
				t.Fatal(err)
			}
			result, err := reader.Inspect(t.Context(), r, e, f.auth.CheckExclusive)
			switch fault {
			case "empty-original", "latest-marker", "recorded-original":
				if err != nil || len(result.Processed.Versions) == 0 || result.Processed.CurrentVersionID != processed.current {
					t.Fatal("did not bind the exact unsealed versions", err)
				}
				if fault == "empty-original" && (len(result.Original.Versions) != 0 || result.Original.CurrentVersionID != "" || result.Original.Versions == nil) {
					t.Fatal("empty original evidence was incomplete")
				}
				if fault == "latest-marker" && result.Processed.CurrentETag != "" {
					t.Fatal("delete marker acquired a payload ETag")
				}
				retry, err := reader.Inspect(t.Context(), r, e, f.auth.CheckExclusive)
				if err != nil || !reflect.DeepEqual(result, retry) {
					t.Fatal("exact retry changed evidence", err)
				}
			default:
				if err == nil || result.Original.Versions != nil || result.Processed.Versions != nil ||
					(fault == "writer-fence-lost" && !errors.Is(err, ErrPrivateUploadWriteFenceRequired)) {
					t.Fatal("unsafe or unavailable storage produced review evidence", err)
				}
			}
			if f.wire.puts != 0 || len(f.wire.deletes) != 0 || len(f.wire.policies) != 0 {
				t.Fatal("terminal inspection performed a mutation")
			}
		})
	}
}
