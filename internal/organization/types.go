// Package organization owns operational reporting and geographic data. Reporting
// membership never grants authentication roles or administrative permissions.
package organization

import (
	"errors"
	"time"
)

var (
	ErrInvalid    = errors.New("invalid organization command")
	ErrForbidden  = errors.New("organization authority required")
	ErrConflict   = errors.New("organization revision or hierarchy conflict")
	ErrNotFound   = errors.New("organization resource not found")
	ErrIncomplete = errors.New("organization authority is unavailable")
)

const (
	CreateGeography       = "CREATE_GEOGRAPHY"
	UpdateGeography       = "UPDATE_GEOGRAPHY"
	ReparentGeography     = "REPARENT_GEOGRAPHY"
	CreateReportingNode   = "CREATE_REPORTING_NODE"
	UpdateReportingNode   = "UPDATE_REPORTING_NODE"
	ReparentReportingNode = "REPARENT_REPORTING_NODE"
	AssignReportingMember = "ASSIGN_REPORTING_MEMBER"
	EndReportingMember    = "END_REPORTING_MEMBER"
)

type Authorization struct {
	TenantID, Country, ChangeID, RequestedBy, ApprovedBy, Reason string
	// GlobalAuthority is supplied by the authenticated server executor only.
	// Payloads cannot set it, and a reporting title never establishes it.
	GlobalAuthority bool
}

type Geography struct {
	ID                    string    `json:"id"`
	ParentID              string    `json:"parent_id,omitempty"`
	Country               string    `json:"country"`
	Kind                  string    `json:"kind"`
	Level                 int       `json:"level"`
	Code                  string    `json:"code"`
	Name                  string    `json:"name"`
	ZoneCode              string    `json:"zone_code,omitempty"`
	PostalCodes           []string  `json:"postal_codes"`
	LatitudeMicrodegrees  *int64    `json:"latitude_microdegrees,omitempty"`
	LongitudeMicrodegrees *int64    `json:"longitude_microdegrees,omitempty"`
	RadiusMeters          int64     `json:"radius_meters"`
	Revision              int64     `json:"revision"`
	UpdatedAt             time.Time `json:"updated_at"`
}

type GeographyInput struct {
	ID                    string   `json:"id"`
	ParentID              string   `json:"parent_id,omitempty"`
	Kind                  string   `json:"kind"`
	Code                  string   `json:"code"`
	Name                  string   `json:"name"`
	ZoneCode              string   `json:"zone_code,omitempty"`
	PostalCodes           []string `json:"postal_codes,omitempty"`
	LatitudeMicrodegrees  *int64   `json:"latitude_microdegrees,omitempty"`
	LongitudeMicrodegrees *int64   `json:"longitude_microdegrees,omitempty"`
	RadiusMeters          int64    `json:"radius_meters,omitempty"`
}
type GeographyUpdate struct {
	NodeID                string   `json:"node_id"`
	ExpectedRevision      int64    `json:"expected_revision"`
	Name                  string   `json:"name"`
	ZoneCode              string   `json:"zone_code,omitempty"`
	PostalCodes           []string `json:"postal_codes"`
	LatitudeMicrodegrees  *int64   `json:"latitude_microdegrees,omitempty"`
	LongitudeMicrodegrees *int64   `json:"longitude_microdegrees,omitempty"`
	RadiusMeters          int64    `json:"radius_meters"`
}
type ReparentInput struct {
	NodeID           string `json:"node_id"`
	ExpectedRevision int64  `json:"expected_revision"`
	ParentID         string `json:"parent_id"`
}

type ReportingNode struct {
	ID             string    `json:"id"`
	ParentID       string    `json:"parent_id,omitempty"`
	Country        string    `json:"country"`
	Level          int       `json:"level"`
	RoleCode       string    `json:"role_code"`
	RoleTitle      string    `json:"role_title"`
	GeographyID    string    `json:"geography_id"`
	Name           string    `json:"name"`
	Direction      string    `json:"direction,omitempty"`
	DivisionNumber int       `json:"division_number,omitempty"`
	Revision       int64     `json:"revision"`
	UpdatedAt      time.Time `json:"updated_at"`
}
type ReportingInput struct {
	ID             string `json:"id"`
	ParentID       string `json:"parent_id,omitempty"`
	Level          int    `json:"level"`
	GeographyID    string `json:"geography_id"`
	Name           string `json:"name"`
	Direction      string `json:"direction,omitempty"`
	DivisionNumber int    `json:"division_number,omitempty"`
}
type ReportingUpdate struct {
	NodeID           string `json:"node_id"`
	ExpectedRevision int64  `json:"expected_revision"`
	GeographyID      string `json:"geography_id"`
	Name             string `json:"name"`
}

type Membership struct {
	ID         string     `json:"id"`
	NodeID     string     `json:"node_id"`
	IdentityID string     `json:"identity_id"`
	IsPrimary  bool       `json:"is_primary"`
	ValidFrom  time.Time  `json:"valid_from"`
	ValidUntil *time.Time `json:"valid_until,omitempty"`
	Revision   int64      `json:"revision"`
	UpdatedAt  time.Time  `json:"updated_at"`
	Active     bool       `json:"active"`
}
type MembershipInput struct {
	ID         string     `json:"id"`
	NodeID     string     `json:"node_id"`
	IdentityID string     `json:"identity_id"`
	IsPrimary  *bool      `json:"is_primary,omitempty"`
	ValidFrom  time.Time  `json:"valid_from,omitempty"`
	ValidUntil *time.Time `json:"valid_until,omitempty"`
}
type MembershipEnd struct {
	MembershipID     string    `json:"membership_id"`
	ExpectedRevision int64     `json:"expected_revision"`
	ValidUntil       time.Time `json:"valid_until,omitempty"`
}

type RoleDefinition struct {
	Level           int      `json:"level"`
	Code            string   `json:"code"`
	Title           string   `json:"title"`
	Directions      []string `json:"directions"`
	DivisionNumbers []int    `json:"division_numbers"`
}

func RoleDefinitions() []RoleDefinition {
	titles := []struct{ code, title string }{
		{"NATIONAL_HEAD", "National Head"}, {"ZONE_HEAD", "Zone Head (NEWS)"}, {"STATE_HEAD", "State Head"}, {"DIVISIONAL_HEAD", "Divisional Head (4)"},
		{"DISTRICT_HEAD", "District Head"}, {"REGIONAL_HEAD", "Regional Head (NEWS)"}, {"ZONAL_HEAD", "Zonal Head"}, {"MARKETING_MANAGER", "Marketing Manager"},
		{"AREA_MANAGER", "Area Manager"}, {"FIELD_OFFICER", "Field Officer"}, {"DELIVERY_BOY", "Delivery Boy"}, {"END_USER", "End User"},
	}
	result := make([]RoleDefinition, 0, len(titles))
	for i, item := range titles {
		r := RoleDefinition{Level: i + 1, Code: item.code, Title: item.title, Directions: []string{}, DivisionNumbers: []int{}}
		if r.Level == 2 || r.Level == 6 {
			r.Directions = []string{"N", "E", "W", "S"}
		}
		if r.Level == 4 {
			r.DivisionNumbers = []int{1, 2, 3, 4}
		}
		result = append(result, r)
	}
	return result
}

type Workspace struct {
	Country         string           `json:"country"`
	Geography       []Geography      `json:"geography"`
	ReportingNodes  []ReportingNode  `json:"reporting_nodes"`
	Members         []Membership     `json:"members"`
	RoleDefinitions []RoleDefinition `json:"role_definitions"`
	HasMore         bool             `json:"has_more"`
	SnapshotAt      time.Time        `json:"snapshot_at"`
}
type MemberPage struct {
	Items      []Membership `json:"items"`
	NextCursor string       `json:"next_cursor,omitempty"`
}
