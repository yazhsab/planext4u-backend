// Package classifiedgeo resolves explicit registered listing boundaries.
// Districts and neighborhoods are independently governed; names are not proof.
package classifiedgeo

import (
	"errors"
	"time"
)

var (
	ErrInvalid     = errors.New("invalid classified geography")
	ErrForbidden   = errors.New("classified geography authority denied")
	ErrConflict    = errors.New("classified geography revision conflict")
	ErrUnavailable = errors.New("classified geography authority unavailable")
)

const (
	CreateArea     = "CREATE_CLASSIFIED_AREA"
	UpdateArea     = "UPDATE_CLASSIFIED_AREA"
	AssignDistrict = "ASSIGN_CLASSIFIED_DISTRICT"
)

type Authorization struct{ TenantID, Country, ChangeID, RequestedBy, ApprovedBy, Reason string }
type Area struct {
	ID        string    `json:"id"`
	Kind      string    `json:"kind"`
	ParentID  string    `json:"parent_id"`
	Code      string    `json:"code"`
	Name      string    `json:"name"`
	Active    bool      `json:"active"`
	Revision  int64     `json:"revision"`
	UpdatedAt time.Time `json:"updated_at"`
}
type AreaInput struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	ParentID string `json:"parent_id"`
	Code     string `json:"code"`
	Name     string `json:"name"`
}
type AreaUpdate struct {
	AreaID           string `json:"area_id"`
	ExpectedRevision int64  `json:"expected_revision"`
	Name             string `json:"name"`
	Active           bool   `json:"active"`
}
type DistrictAssignment struct {
	CityID     string    `json:"city_id"`
	DistrictID string    `json:"district_id"`
	Revision   int64     `json:"revision"`
	UpdatedAt  time.Time `json:"updated_at"`
}
type DistrictInput struct {
	CityID           string `json:"city_id"`
	DistrictID       string `json:"district_id"`
	ExpectedRevision int64  `json:"expected_revision"`
}
type Option struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	Name     string `json:"name"`
	ParentID string `json:"parent_id,omitempty"`
	ZoneCode string `json:"zone_code,omitempty"`
	Revision int64  `json:"revision"`
}
type OptionPage struct {
	Items      []Option `json:"items"`
	NextCursor string   `json:"next_cursor,omitempty"`
}
type AreaPage struct {
	Items      []Area `json:"items"`
	NextCursor string `json:"next_cursor,omitempty"`
}
type Location struct {
	CityID               string `json:"city_id"`
	CityName             string `json:"city_name"`
	CityRevision         int64  `json:"city_revision"`
	StateID              string `json:"state_id"`
	StateName            string `json:"state_name"`
	StateRevision        int64  `json:"state_revision"`
	CountryID            string `json:"country_id"`
	CountryName          string `json:"country_name"`
	ZoneCode             string `json:"zone_code,omitempty"`
	DistrictID           string `json:"district_id,omitempty"`
	DistrictActive       bool   `json:"district_active"`
	DistrictName         string `json:"district_name,omitempty"`
	DistrictRevision     int64  `json:"district_revision,omitempty"`
	AssignmentRevision   int64  `json:"assignment_revision,omitempty"`
	NeighborhoodID       string `json:"neighborhood_id,omitempty"`
	NeighborhoodName     string `json:"neighborhood_name,omitempty"`
	NeighborhoodRevision int64  `json:"neighborhood_revision,omitempty"`
}
