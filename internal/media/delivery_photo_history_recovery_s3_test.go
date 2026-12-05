//go:build linux || darwin

package media

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

func reviewedHistoricalPhoto(t *testing.T) *photoRecoveryFixture {
	t.Helper()
	f := newPhotoRecoveryFixture(t)
	for _, bucket := range f.wire.buckets {
		older := f.wire.now.Add(-24 * time.Hour)
		bucket.versions = append(bucket.versions,
			ObjectVersionEntry{VersionID: "historical-payload", LastModified: older},
			ObjectVersionEntry{VersionID: "historical-marker", DeleteMarker: true, LastModified: older})
	}
	inventory, err := f.broker.reader.InspectPhotoBundleRecovery(t.Context(), f.request, f.broker.authority)
	if err != nil {
		t.Fatal(err)
	}
	f.auth.Historical = &PhotoHistoricalRecoveryInventory{Inventory: inventory, SHA256: strings.Repeat("8", 64)}
	return f
}

func TestHistoricalPhotoRecoveryStopsOnDriftDuringDeletion(t *testing.T) {
	f := reviewedHistoricalPhoto(t)
	processed := f.wire.buckets[f.cfg.Binding.ProcessedBucket]
	f.wire.afterMutation = func(r *http.Request) {
		if r.Method == http.MethodDelete && len(f.wire.deletes) == 1 {
			processed.versions = append(processed.versions,
				ObjectVersionEntry{VersionID: "unreviewed", LastModified: f.wire.now.Add(-24 * time.Hour)})
		}
	}
	if proof, err := f.broker.RecoverHistoricalPhotoBundle(t.Context(), f.request); proof != "" ||
		!errors.Is(err, ErrVersionPurgeBlocked) || f.wire.puts != 2 || len(f.wire.deletes) != 1 {
		t.Fatal("provider drift during deletion did not stop further effects", proof, err, f.wire.puts, f.wire.deletes)
	}
	if proof, err := f.broker.RecoverHistoricalPhotoBundle(t.Context(), f.request); proof != "" ||
		!errors.Is(err, ErrVersionPurgeBlocked) || f.wire.puts != 2 || len(f.wire.deletes) != 1 {
		t.Fatal("retry accepted a version outside the approved inventory", proof, err, f.wire.puts, f.wire.deletes)
	}
}

func TestHistoricalPhotoRecoveryRetriesExactScopedDeletes(t *testing.T) {
	for _, fault := range []string{"barrier-reply", "delete-reply", "broker-reply"} {
		t.Run(fault, func(t *testing.T) {
			f := reviewedHistoricalPhoto(t)
			original := f.wire.buckets[f.cfg.Binding.OriginalBucket]
			switch fault {
			case "barrier-reply":
				original.losePut = true
			case "delete-reply":
				original.loseDelete = "historical-payload"
			case "broker-reply":
				f.loseAcknowledgement = true
			}
			if proof, err := f.broker.RecoverHistoricalPhotoBundle(t.Context(), f.request); proof != "" || err == nil {
				t.Fatal("ambiguous reply was treated as completion", err)
			}
			f.loseAcknowledgement = false
			proof, err := f.broker.RecoverHistoricalPhotoBundle(t.Context(), f.request)
			if err != nil || !validSignaturePurgeDigest(proof) || f.wire.puts != 2 || len(f.wire.deletes) != 6 || len(f.wire.policies) != 8 {
				t.Fatal("exact retry failed or duplicated a provider effect", proof, err, f.wire.puts, f.wire.deletes, len(f.wire.policies))
			}
			for i, deleted := range f.wire.deletes {
				if strings.HasSuffix(deleted, ":historical-marker") != (i >= 4) {
					t.Fatal("marker deleted before payloads were gone", f.wire.deletes)
				}
			}
			if got, err := f.broker.RecoverHistoricalPhotoBundle(t.Context(), f.request); err != nil || got != proof ||
				f.wire.puts != 2 || len(f.wire.deletes) != 6 || len(f.wire.policies) != 8 {
				t.Fatal("completed retry changed proof or repeated provider effects", got, err)
			}
			for _, bucket := range f.wire.buckets {
				if len(bucket.versions) != 1 || bucket.current != bucket.versions[0].VersionID {
					t.Fatal("authenticated barrier was not preserved")
				}
			}
		})
	}
}

func TestHistoricalPhotoRecoveryRejectsUnreviewedOrProtectedVersions(t *testing.T) {
	for _, fault := range []string{"no-approval", "added-version", "missing-before-barriers", "changed-marker", "changed-retention", "held", "stricter-cutoff", "historical-barrier", "unsafe-id"} {
		t.Run(fault, func(t *testing.T) {
			f := reviewedHistoricalPhoto(t)
			part := f.wire.buckets[f.cfg.Binding.ProcessedBucket]
			switch fault {
			case "no-approval":
				f.auth.Historical = nil
			case "added-version":
				part.versions = append(part.versions, ObjectVersionEntry{VersionID: "unreviewed", LastModified: f.wire.now.Add(-time.Hour * 24)})
			case "missing-before-barriers":
				part.versions = part.versions[:2]
			case "changed-marker":
				part.versions[2].DeleteMarker = false
			case "changed-retention":
				part.retained = true
			case "held":
				part.hold = true
			case "stricter-cutoff":
				f.auth.Cutoff = f.auth.Pending.Pending.Anchor.LastRetainedAt.Add(-time.Second)
			case "historical-barrier":
				part.versions[1].VersionID = "recreated-old-barrier"
				f.auth.Historical.Inventory.Processed.Versions[1].VersionID = "recreated-old-barrier"
				// Keep the same, canonical order while replacing the candidate.
				f.auth.Historical.Inventory.Processed.Versions[1], f.auth.Historical.Inventory.Processed.Versions[2] =
					f.auth.Historical.Inventory.Processed.Versions[2], f.auth.Historical.Inventory.Processed.Versions[1]
			case "unsafe-id":
				f.auth.Historical.Inventory.Processed.Versions[0].VersionID = "historical-*"
			}
			if proof, err := f.broker.RecoverHistoricalPhotoBundle(t.Context(), f.request); proof != "" || !errors.Is(err, ErrVersionPurgeBlocked) ||
				f.wire.puts != 0 || len(f.wire.deletes) != 0 || len(f.wire.policies) != 0 {
				t.Fatal("unreviewed or protected version reached mutation", proof, err, f.wire.puts, f.wire.deletes)
			}
		})
	}
}
