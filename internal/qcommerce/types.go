package qcommerce

import (
	"errors"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/commercialgeo"
	"github.com/yazhsab/planext4u-backend/internal/inventory"
)

var (
	ErrInvalid     = errors.New("invalid q-commerce request")
	ErrForbidden   = errors.New("q-commerce governance denied")
	ErrConflict    = errors.New("q-commerce authority changed")
	ErrUnavailable = errors.New("q-commerce facility or stock is unavailable")
)

const (
	SetFacility   = "SET_FACILITY"
	ReceiveStock  = "RECEIVE_FACILITY_STOCK"
	TransferStock = "TRANSFER_FACILITY_STOCK"
)

type Authorization struct{ ChangeID, TenantID, Country, RequestedBy, ApprovedBy, Reason string }
type Facility struct {
	ID                string                    `json:"id"`
	Revision          int64                     `json:"revision"`
	Kind              string                    `json:"kind"`
	ParentID          string                    `json:"parent_id,omitempty"`
	ParentRevision    int64                     `json:"parent_revision,omitempty"`
	Name              string                    `json:"name"`
	CityID            string                    `json:"city_id"`
	Coordinates       commercialgeo.Coordinates `json:"coordinates"`
	RadiusMeters      int64                     `json:"radius_meters"`
	PostalCodes       []string                  `json:"postal_codes"`
	RiderIDs          []string                  `json:"rider_ids"`
	EvidenceReference string                    `json:"evidence_reference"`
	ValidUntil        time.Time                 `json:"valid_until"`
	Active            bool                      `json:"active"`
}
type FacilityInput struct {
	ExpectedRevision  int64                     `json:"expected_revision"`
	Kind              string                    `json:"kind"`
	ParentID          string                    `json:"parent_id,omitempty"`
	Name              string                    `json:"name"`
	CityID            string                    `json:"city_id"`
	Coordinates       commercialgeo.Coordinates `json:"coordinates"`
	RadiusMeters      int64                     `json:"radius_meters"`
	PostalCodes       []string                  `json:"postal_codes"`
	RiderIDs          []string                  `json:"rider_ids"`
	EvidenceReference string                    `json:"evidence_reference"`
	ValidUntil        time.Time                 `json:"valid_until"`
	Active            bool                      `json:"active"`
}
type ReceiveInput struct {
	Reference string           `json:"reference"`
	Lines     []inventory.Line `json:"lines"`
}
type TransferInput struct {
	Reference     string           `json:"reference"`
	DestinationID string           `json:"destination_id"`
	Lines         []inventory.Line `json:"lines"`
}
type ProductAuthority struct {
	ItemID    string `json:"item_id"`
	VariantID string `json:"variant_id"`
	VendorID  string `json:"vendor_id"`
	Revision  int64  `json:"revision"`
}
type RiderAuthority struct {
	RiderID  string `json:"rider_id"`
	Revision int64  `json:"revision"`
}
type Route struct {
	TenantID            string                            `json:"tenant_id"`
	Country             string                            `json:"country"`
	CustomerID          string                            `json:"customer_id"`
	Facility            Facility                          `json:"facility"`
	Destination         commercialgeo.DeliveryLocation    `json:"destination"`
	PostalCode          string                            `json:"postal_code"`
	CommercialDecisions []commercialgeo.Decision          `json:"commercial_decisions"`
	GeographyPath       []commercialgeo.GeographyRevision `json:"geography_path"`
	Lines               []inventory.Line                  `json:"lines"`
	Products            []ProductAuthority                `json:"products"`
	Riders              []RiderAuthority                  `json:"riders"`
	DistanceMeters      int64                             `json:"distance_meters"`
	Fingerprint         string                            `json:"fingerprint"`
}
type Stock struct {
	FacilityID string `json:"facility_id"`
	VariantID  string `json:"variant_id"`
	Available  int64  `json:"available_quantity"`
	Revision   int64  `json:"revision"`
	Reconciled bool   `json:"reconciled"`
}
type Workspace struct {
	Country    string     `json:"country"`
	Facilities []Facility `json:"facilities"`
	Stock      []Stock    `json:"stock"`
	HasMore    bool       `json:"has_more"`
}
