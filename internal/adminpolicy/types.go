// Package adminpolicy owns the live, scoped administrative permission matrix.
// Reporting titles and participant job roles never confer admin permissions.
package adminpolicy

import (
	"errors"
	"time"
)

var (
	ErrInvalid     = errors.New("invalid administrator policy")
	ErrForbidden   = errors.New("administrator policy authority required")
	ErrConflict    = errors.New("administrator policy revision changed")
	ErrUnavailable = errors.New("administrator policy is unavailable")
)

const (
	SuperAdmin        = "SUPER_ADMIN"
	PlatformAdmin     = "PLATFORM_ADMIN"
	TenantAdmin       = "TENANT_ADMIN"
	ProgramAdmin      = "PROGRAM_ADMIN"
	ContentAdmin      = "CONTENT_ADMIN"
	PromotionManager  = "PROMOTION_MANAGER"
	ParticipantAdmin  = "PARTICIPANT_ADMIN"
	Viewer            = "VIEWER"
	PartnerHub        = "PARTNER_HUB"
	ProgramSetup      = "PROGRAM_SETUP"
	AdminToolkit      = "ADMIN_TOOLKIT"
	IntegrationHub    = "INTEGRATION_HUB"
	Communications    = "COMMUNICATIONS"
	Settings          = "SETTINGS"
	FoundationTools   = "FOUNDATION_TOOLS"
	ExperienceStudio  = "EXPERIENCE_STUDIO"
	MembershipTiering = "MEMBERSHIP_TIERING"
	Read              = "READ"
	Create            = "CREATE"
	Update            = "UPDATE"
	Delete            = "DELETE"
	Publish           = "PUBLISH"
	SetPermission     = "SET_PERMISSION"
	SetAdminRoles     = "SET_ADMIN_ROLES"
	CapabilityAccess  = "admin.access.manage"
	CapabilityGlobal  = "admin.country.global"
)

var Roles = []string{SuperAdmin, PlatformAdmin, TenantAdmin, ProgramAdmin, ContentAdmin, PromotionManager, ParticipantAdmin, Viewer}
var Sections = []string{PartnerHub, ProgramSetup, AdminToolkit, IntegrationHub, Communications, Settings, FoundationTools, ExperienceStudio, MembershipTiering}
var Actions = []string{Read, Create, Update, Delete, Publish}

type Cell struct {
	Role    string `json:"role"`
	Section string `json:"section"`
	Action  string `json:"action"`
	Allowed bool   `json:"allowed"`
}
type Permission struct {
	Section string `json:"section"`
	Action  string `json:"action"`
	Allowed bool   `json:"allowed"`
}
type Binding struct {
	SubjectID string    `json:"subject_id"`
	Roles     []string  `json:"roles"`
	Revision  int64     `json:"revision"`
	UpdatedAt time.Time `json:"updated_at"`
}
type Access struct {
	Roles          []string        `json:"roles"`
	Permissions    []Permission    `json:"permissions"`
	Capabilities   map[string]bool `json:"-"`
	Revision       int64           `json:"revision"`
	GlobalRevision int64           `json:"global_revision"`
	Managed        bool            `json:"managed"`
}

func (a Access) Allows(section, action string) bool {
	for _, p := range a.Permissions {
		if p.Section == section && p.Action == action {
			return p.Allowed
		}
	}
	return false
}
func (a Access) Super() bool {
	for _, r := range a.Roles {
		if r == SuperAdmin {
			return true
		}
	}
	return false
}

type Workspace struct {
	Revision            int64     `json:"revision"`
	GlobalRevision      int64     `json:"global_revision"`
	Roles               []string  `json:"roles"`
	Sections            []string  `json:"sections"`
	Actions             []string  `json:"actions"`
	Cells               []Cell    `json:"cells"`
	Bindings            []Binding `json:"bindings"`
	LegacyCompatibility string    `json:"legacy_compatibility"`
}
type Authorization struct {
	TenantID, Country, ChangeID, RequestedBy, ApprovedBy, Reason string
	ApprovedRoles                                                []string
}
type PermissionInput struct {
	ExpectedRevision int64  `json:"expected_revision"`
	Global           bool   `json:"global"`
	Role             string `json:"role"`
	Section          string `json:"section"`
	Action           string `json:"action"`
	Allowed          *bool  `json:"allowed"`
}
type BindingInput struct {
	SubjectID        string    `json:"subject_id"`
	Roles            *[]string `json:"roles"`
	ExpectedRevision int64     `json:"expected_revision"`
}
