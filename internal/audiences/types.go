package audiences

import (
	"errors"
	"time"
)

const (
	Create     = "CREATE_AUDIENCE"
	Update     = "UPDATE_AUDIENCE"
	Deactivate = "DEACTIVATE_AUDIENCE"
	SetMembers = "SET_AUDIENCE_MEMBERS"
	Recompute  = "RECOMPUTE_AUDIENCE"
	Static     = "STATIC"
	Dynamic    = "DYNAMIC"
)

var (
	ErrInvalid     = errors.New("invalid audience command")
	ErrForbidden   = errors.New("audience authority required")
	ErrConflict    = errors.New("audience revision or generation conflict")
	ErrNotFound    = errors.New("audience not found")
	ErrUnavailable = errors.New("audience source authority unavailable")
)

type Authorization struct{ TenantID, Country, ChangeID, RequestedBy, ApprovedBy, Reason string }
type Metric struct {
	Key string `json:"key"`
	Min *int64 `json:"min,omitempty"`
	Max *int64 `json:"max,omitempty"`
}
type Rule struct {
	Roles                   []string          `json:"roles,omitempty"`
	PrimaryRoleOnly         bool              `json:"primary_role_only"`
	Statuses                []string          `json:"statuses,omitempty"`
	GeographyID             string            `json:"geography_id,omitempty"`
	ReportingNodeID         string            `json:"reporting_node_id,omitempty"`
	PrimaryOrganizationOnly bool              `json:"primary_organization_only"`
	Attributes              map[string]string `json:"attributes,omitempty"`
	Metrics                 []Metric          `json:"metrics,omitempty"`
	MinTenureDays           *int              `json:"min_tenure_days,omitempty"`
	MaxTenureDays           *int              `json:"max_tenure_days,omitempty"`
}
type Input struct {
	ID               string `json:"id"`
	ExpectedRevision int64  `json:"expected_revision"`
	Name             string `json:"name"`
	Kind             string `json:"kind"`
	Enabled          *bool  `json:"enabled"`
	Rule             *Rule  `json:"rule,omitempty"`
	ScheduleSeconds  int    `json:"schedule_seconds"`
}
type RevisionInput struct {
	AudienceID       string `json:"audience_id"`
	ExpectedRevision int64  `json:"expected_revision"`
}
type MembersInput struct {
	AudienceID       string   `json:"audience_id"`
	ExpectedRevision int64    `json:"expected_revision"`
	IdentityIDs      []string `json:"identity_ids"`
}
type Audience struct {
	ID                 string     `json:"id"`
	Name               string     `json:"name"`
	Kind               string     `json:"kind"`
	Enabled            bool       `json:"enabled"`
	Rule               *Rule      `json:"rule,omitempty"`
	ScheduleSeconds    int        `json:"schedule_seconds"`
	Revision           int64      `json:"revision"`
	MembershipRevision int64      `json:"membership_revision"`
	ComputedRevision   int64      `json:"computed_revision"`
	MemberCount        int        `json:"member_count"`
	LastComputedAt     *time.Time `json:"last_computed_at,omitempty"`
	NextRunAt          *time.Time `json:"next_run_at,omitempty"`
	LastErrorCode      string     `json:"last_error_code,omitempty"`
	UpdatedAt          time.Time  `json:"updated_at"`
}
type Workspace struct {
	Country    string     `json:"country"`
	Items      []Audience `json:"items"`
	NextCursor string     `json:"next_cursor,omitempty"`
	SnapshotAt time.Time  `json:"snapshot_at"`
}
type MemberPage struct {
	Items              []string `json:"items"`
	NextCursor         string   `json:"next_cursor,omitempty"`
	MembershipRevision int64    `json:"membership_revision"`
	ComputedRevision   int64    `json:"computed_revision"`
}
