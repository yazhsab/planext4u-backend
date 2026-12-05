// Package commercialgeo enforces the eight PRD vendor reach tiers from
// independently approved location evidence, never from a client distance.
package commercialgeo

import (
	"errors"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/financial"
)

var (
	ErrInvalid    = errors.New("invalid commercial geography request")
	ErrForbidden  = errors.New("commercial geography authority denied")
	ErrConflict   = errors.New("commercial geography revision conflict")
	ErrIncomplete = errors.New("verified commercial geography is unavailable")
	ErrIneligible = errors.New("vendor does not serve this delivery location")
)

const (
	SetVendorReach         = "SET_VENDOR_REACH"
	RevokeVendorReach      = "REVOKE_VENDOR_REACH"
	AttestDeliveryLocation = "ATTEST_DELIVERY_LOCATION"
	RevokeDeliveryLocation = "REVOKE_DELIVERY_LOCATION"
	Version                = financial.Version
)

type Scope struct{ TenantID, Country, CustomerID string }
type Authorization struct {
	ChangeID    string
	TenantID    string
	Country     string
	RequestedBy string
	ApprovedBy  string
	Reason      string
}

// Coordinates use integral microdegrees, including valid zero coordinates.
type Coordinates struct {
	Latitude  int64 `json:"latitude_microdegrees"`
	Longitude int64 `json:"longitude_microdegrees"`
}
type GeographyRevision struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	Revision int64  `json:"revision"`
	ZoneCode string `json:"zone_code,omitempty"`
}
type VendorReach struct {
	VendorID            string      `json:"vendor_id"`
	Revision            int64       `json:"revision"`
	ApplicationRevision int64       `json:"application_revision"`
	Tier                string      `json:"tier"`
	CityID              string      `json:"city_id"`
	Coordinates         Coordinates `json:"coordinates"`
	StateIDs            []string    `json:"state_ids"`
	EvidenceReference   string      `json:"evidence_reference"`
	ValidUntil          time.Time   `json:"valid_until"`
	Active              bool        `json:"active"`
}
type DeliveryLocation struct {
	AddressID          string      `json:"address_id"`
	CustomerID         string      `json:"customer_id"`
	Revision           int64       `json:"revision"`
	AddressRevision    int64       `json:"address_revision"`
	AddressFingerprint string      `json:"address_fingerprint"`
	CityID             string      `json:"city_id"`
	Coordinates        Coordinates `json:"coordinates"`
	EvidenceReference  string      `json:"evidence_reference"`
	ValidUntil         time.Time   `json:"valid_until"`
	Active             bool        `json:"active"`
}
type VendorReachInput struct {
	ExpectedRevision    int64       `json:"expected_revision"`
	ApplicationRevision int64       `json:"application_revision"`
	Tier                string      `json:"tier"`
	CityID              string      `json:"city_id"`
	Coordinates         Coordinates `json:"coordinates"`
	StateIDs            []string    `json:"state_ids"`
	EvidenceReference   string      `json:"evidence_reference"`
	ValidUntil          time.Time   `json:"valid_until"`
}
type DeliveryLocationInput struct {
	ExpectedRevision  int64       `json:"expected_revision"`
	CustomerID        string      `json:"customer_id"`
	AddressRevision   int64       `json:"address_revision"`
	CityID            string      `json:"city_id"`
	Coordinates       Coordinates `json:"coordinates"`
	EvidenceReference string      `json:"evidence_reference"`
	ValidUntil        time.Time   `json:"valid_until"`
}
type RevokeInput struct {
	ExpectedRevision int64 `json:"expected_revision"`
}

// Decision is an immutable quote snapshot. Its fingerprint binds all authority
// facts. Placement must validate it in the durable authorization transaction.
type Decision struct {
	Enforced         bool                `json:"enforced"`
	PolicyVersion    string              `json:"policy_version"`
	TenantID         string              `json:"tenant_id"`
	Country          string              `json:"country"`
	CustomerID       string              `json:"customer_id"`
	Vendor           VendorReach         `json:"vendor"`
	Delivery         DeliveryLocation    `json:"delivery"`
	VendorPath       []GeographyRevision `json:"vendor_path"`
	DeliveryPath     []GeographyRevision `json:"delivery_path"`
	AssignedStates   []GeographyRevision `json:"assigned_states"`
	VendorDistrict   *DistrictRevision   `json:"vendor_district,omitempty"`
	DeliveryDistrict *DistrictRevision   `json:"delivery_district,omitempty"`
	DistanceMeters   int64               `json:"distance_meters"`
	RadiusMeters     int64               `json:"radius_meters"`
	Fingerprint      string              `json:"fingerprint"`
}
type Workspace struct {
	Country           string                 `json:"country"`
	VendorReach       []VendorReach          `json:"vendor_reach"`
	DeliveryLocations []DeliveryLocation     `json:"delivery_locations"`
	Tiers             []financial.VendorTier `json:"tiers"`
	HasMore           bool                   `json:"has_more"`
	SnapshotAt        time.Time              `json:"snapshot_at"`
}
