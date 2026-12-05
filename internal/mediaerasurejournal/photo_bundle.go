package mediaerasurejournal

import "context"

const photoJournalFormat = "p4u-media-erasure-photo-journal-v1"

// PhotoBundleAnchor binds the second object and exact delivery ownership to
// the original version already recorded in Anchor.ProviderVersionID/SHA256.
// Keys are derived from the scope, private-v1 and the original checksum. No
// caller-supplied storage path can widen the approved object set.
type PhotoBundleAnchor struct {
	OrderID           string `json:"order_id"`
	CustomerID        string `json:"customer_id"`
	UsedPhotoID       string `json:"used_photo_id"`
	ProcessingVersion string `json:"processing_version"`
	DerivedVersionID  string `json:"derived_version_id"`
	DerivedSHA256     string `json:"derived_sha256"`
}

func (p PhotoBundleAnchor) valid(assetID string) bool {
	return canonicalUUID(p.OrderID) && canonicalUUID(p.CustomerID) && canonicalUUID(p.UsedPhotoID) &&
		p.UsedPhotoID != assetID && p.ProcessingVersion == "private-v1" && validDigest(p.DerivedSHA256) &&
		p.DerivedVersionID != "null" && len(p.DerivedVersionID) <= 1024 && versionFormat.MatchString(p.DerivedVersionID)
}

// ProvisionDeliveryPhotoDirectory explicitly provisions a separate journal
// format for original-and-derived photo receipts. Signature tooling cannot
// open it, even if an operator mistakenly supplies the same ID and key.
func ProvisionDeliveryPhotoDirectory(ctx context.Context, path, journalID string, key []byte) error {
	return provisionDirectoryForCohort(ctx, path, journalID, key, CohortUnusedDeliveryPhoto)
}

func OpenDeliveryPhotoDirectory(ctx context.Context, path, journalID string, key []byte) (*Directory, error) {
	return openDirectoryForCohort(ctx, path, journalID, key, CohortUnusedDeliveryPhoto)
}

func (d *Directory) journalFormat() string {
	if d.cohort == CohortUnusedDeliveryPhoto {
		return photoJournalFormat
	}
	return format
}

// The empty value preserves every existing signature checkpoint's bytes.
func (d *Directory) checkpointCohort() Cohort {
	if d.cohort == CohortUnusedDeliveryPhoto {
		return CohortUnusedDeliveryPhoto
	}
	return ""
}

func (d *Directory) acceptsAnchor(anchor Anchor) bool {
	return d != nil && anchor.Cohort == d.cohort && anchor.valid()
}
