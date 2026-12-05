// Package participants owns business job roles and operational status. Neither
// job role nor reporting membership confers an administrative permission.
package participants

import (
	"errors"
	"time"
)

const (
	Register   = "REGISTER_PARTICIPANT"
	Update     = "UPDATE_PARTICIPANT"
	SetStatus  = "SET_PARTICIPANT_STATUS"
	Online     = "ONLINE"
	Registered = "REGISTERED"
	Rejected   = "REJECTED"
)

var Roles = []string{"RETAILER_OWNER", "PROGRAM_SUPPORT", "AREA_SALES_MANAGER", "DISTRIBUTOR_SALES_REP", "INVENTORY_ADMIN"}
var Statuses = []string{Online, Registered, Rejected}
var (
	ErrInvalid     = errors.New("invalid participant command")
	ErrForbidden   = errors.New("participant authority required")
	ErrConflict    = errors.New("participant revision conflict")
	ErrNotFound    = errors.New("participant not found")
	ErrUnavailable = errors.New("participant authority unavailable")
)

type Authorization struct{ TenantID, Country, ChangeID, RequestedBy, ApprovedBy, Reason string }
type Profile struct {
	IdentityID         string            `json:"identity_id"`
	Roles              []string          `json:"roles"`
	PrimaryRole        string            `json:"primary_role"`
	Status             string            `json:"status"`
	Attributes         map[string]string `json:"attributes"`
	Metrics            map[string]int64  `json:"metrics"`
	Revision           int64             `json:"revision"`
	JoinedAt           time.Time         `json:"joined_at"`
	EnrolledAt         time.Time         `json:"enrolled_at"`
	StatusChangedAt    time.Time         `json:"status_changed_at"`
	UpdatedAt          time.Time         `json:"updated_at"`
	OperationalAllowed bool              `json:"operational_allowed"`
}
type Input struct {
	IdentityID       string            `json:"identity_id"`
	ExpectedRevision int64             `json:"expected_revision"`
	Roles            []string          `json:"roles"`
	PrimaryRole      string            `json:"primary_role"`
	Attributes       map[string]string `json:"attributes"`
	Metrics          map[string]int64  `json:"metrics"`
}
type StatusInput struct {
	IdentityID            string `json:"identity_id"`
	ExpectedRevision      int64  `json:"expected_revision"`
	Status                string `json:"status"`
	VerificationReference string `json:"verification_reference,omitempty"`
}
type Event struct {
	Revision              int64     `json:"revision"`
	Status                string    `json:"status"`
	EffectiveAt           time.Time `json:"effective_at"`
	VerificationReference string    `json:"verification_reference,omitempty"`
	ChangeID              string    `json:"change_id"`
}
type Workspace struct {
	Country    string    `json:"country"`
	Roles      []string  `json:"roles"`
	Statuses   []string  `json:"statuses"`
	Items      []Profile `json:"items"`
	NextCursor string    `json:"next_cursor,omitempty"`
	SnapshotAt time.Time `json:"snapshot_at"`
}
