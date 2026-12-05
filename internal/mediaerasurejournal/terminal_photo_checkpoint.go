package mediaerasurejournal

import (
	"math"
	"strings"
)

const maxTerminalPhotoRecords = MaxInventoryFiles

// TerminalPhotoCheckpointRecord commits to the durable restored-owner receipt.
// It contains no provider key, version locator or customer identifier.
type TerminalPhotoCheckpointRecord struct {
	Scope              RestoreScope `json:"scope"`
	AssetID            string       `json:"asset_id"`
	VerificationSHA256 string       `json:"verification_sha256"`
	RestoreID          string       `json:"restore_id"`
	AdoptedGeneration  uint64       `json:"adopted_generation"`
}

func (r TerminalPhotoCheckpointRecord) index() string {
	return r.Scope.NamespaceID + ":" + r.AssetID
}

func (c Checkpoint) validTerminalPhotoCheckpointRecords() bool {
	records := c.TerminalPhotos
	if len(records) == 0 {
		return true
	}
	if c.Cohort != CohortUnusedDeliveryPhoto || len(records) > maxTerminalPhotoRecords {
		return false
	}
	assets := make(map[string]struct{}, len(records))
	generations := make(map[uint64]struct{}, len(records))
	var last TerminalPhotoCheckpointRecord
	for _, record := range records {
		scope := record.Scope
		_, duplicate := assets[record.AssetID]
		_, repeatedAdoption := generations[record.AdoptedGeneration]
		if duplicate || repeatedAdoption || !canonicalUUID(record.RestoreID) || record.AdoptedGeneration < 2 ||
			record.AdoptedGeneration > c.Generation || record.AdoptedGeneration > math.MaxInt64 || record.index() <= last.index() ||
			scope.Country != "IN" || !canonicalUUID(scope.NamespaceID) || !canonicalUUID(scope.TenantID) ||
			!canonicalUUID(record.AssetID) || !validDigest(scope.NamespaceSHA256) || !validDigest(record.VerificationSHA256) ||
			scope.NamespaceID == last.Scope.NamespaceID && scope != last.Scope {
			return false
		}
		assets[record.AssetID] = struct{}{}
		generations[record.AdoptedGeneration] = struct{}{}
		last = record
	}
	return true
}

// TerminalPhotoReceiptsSHA256 is the expected set of receipt commitments for a
// pinned owner scope. Asset IDs are canonical UUIDs in ascending order; each
// line binds that asset to its independent verification digest.
func (c Checkpoint) TerminalPhotoReceiptsSHA256(scope RestoreScope) (string, error) {
	var lines []string
	for _, record := range c.TerminalPhotos {
		if record.Scope.NamespaceID == scope.NamespaceID {
			if record.Scope != scope {
				return "", ErrCheckpointMismatch
			}
			lines = append(lines, record.AssetID+":"+record.VerificationSHA256)
		}
	}
	if len(lines) == 0 {
		return "", nil
	}
	return digest([]byte(strings.Join(lines, "\n"))), nil
}

func (c Checkpoint) terminalPhotoPinMatches(pin RestorePin) bool {
	for _, record := range c.TerminalPhotos {
		if record.Scope.NamespaceID == pin.Scope.NamespaceID &&
			(record.Scope != pin.Scope || record.AdoptedGeneration == c.Generation && record.RestoreID != pin.RestoreID) {
			return false
		}
	}
	return true
}
