package adminpolicy

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/erasurepolicy"
)

type Requirement struct {
	Section   string
	Actions   []string
	SuperOnly bool
}

// CommandRequirement follows the actual domain/action semantics. UPSERT needs
// both create and update, since a caller cannot assert that a target is new.
func CommandRequirement(c adminops.Command, readOnly bool) (Requirement, bool) {
	section := domainSections(string(c.Domain))[0]
	action := c.Action
	if adminops.IsCarrierConsignmentApproval(c) {
		if readOnly {
			return Requirement{PartnerHub, []string{Read}, false}, true
		}
		return Requirement{PartnerHub, []string{Publish}, false}, true
	}
	if c.Domain == adminops.DomainPolicy {
		if adminops.IsVendorBankReplacement(c) {
			action := Publish
			if readOnly {
				action = Read
			}
			return Requirement{PartnerHub, []string{action}, false}, true
		}
		if erasurepolicy.IsAction(action) || adminops.IsAdCashReconciliation(c) {
			if readOnly {
				return Requirement{ProgramSetup, []string{Read}, false}, true
			}
			return Requirement{ProgramSetup, []string{Publish}, false}, true
		}
		if action == SetPermission || action == SetAdminRoles {
			return Requirement{Settings, []string{Publish}, true}, true
		}
		if strings.Contains(action, "PARTICIPANT") {
			section = PartnerHub
		} else if strings.Contains(action, "AUDIENCE") {
			section = ProgramSetup
		}
	}
	if c.Domain == adminops.DomainCountry {
		if action == adminops.ActionCountryUpdate {
			section = Settings
		} else {
			section = FoundationTools
		}
	}
	if c.Domain == adminops.DomainFranchise {
		switch action {
		case "PUBLISH_FINANCIAL_RULES", "RECORD_PROFIT", "AMEND_PROFIT", "POST_DISTRIBUTION", "REVERSE_DISTRIBUTION", "REQUEST_PAYOUT", "CANCEL_PAYOUT", "RETRY_PAYOUT", "APPROVE_RETAINED_RETURN_COSTS", "REVOKE_RETAINED_RETURN_COSTS":
			section = IntegrationHub
		}
	}
	if readOnly {
		return Requirement{section, []string{Read}, false}, true
	}
	var actions []string
	switch action {
	case adminops.ActionPublishOrderEmailTemplate, adminops.ActionScheduleSegmentedPush, adminops.ActionCancelSegmentedPush, "PUBLISH_AD_PLACEMENT", "PUBLISH_REGISTRATION_REWARD_POLICY", "SET_SOCIAL_REWARD_POLICY", "SET_QCOMMERCE_DISPATCH_POLICY", "RECONCILE_FACILITY_STOCK", "APPROVE_RETAINED_RETURN_COSTS", adminops.ActionVendorPromotionApprove, adminops.ActionVendorPromotionReject, adminops.ActionPublishVendorBoostRate:
		actions = []string{Publish}
	case "UPSERT", "UPSERT_PARTICIPANT", "UPSERT_AUDIENCE", "SET_VENDOR_REACH", "ATTEST_DELIVERY_LOCATION", "SET_FACILITY":
		actions = []string{Create, Update}
	case "PUBLISH", "APPROVE", "REJECT", "ACTIVATE", "APPROVE_VENDOR", "REJECT_VENDOR", "APPROVE_RESTAURANT", "APPROVE_PAYOUT", "PUBLISH_FINANCIAL_RULES", "PUBLISH_SUPPLIER_SETTLEMENT_POLICY", "POST_DISTRIBUTION", "REFUND_APPROVE", "REFUND", "RECONCILE", "SET_PARTICIPANT_STATUS":
		actions = []string{Publish}
	case "UNPUBLISH", "PAUSE", "ROLLBACK", "RESTORE":
		actions = []string{Publish}
	case "EXPORT":
		actions = []string{Read}
	case "CREATE_CENTER", "GRANT_LICENSE", "RECORD_PROFIT", "REQUEST_PAYOUT", "MARK_COD_COLLECTED", "ADJUST", "REGISTER_PARTICIPANT", "RECEIVE_FACILITY_STOCK":
		actions = []string{Create}
	case "ASSIGN_REPORTING_MEMBER":
		// Assignment creates a dated membership. Reparenting changes an existing
		// node; ending membership updates its effective end without deleting it.
		actions = []string{Create}
	case "END_REPORTING_MEMBER":
		actions = []string{Update}
	case "TRANSFER_FACILITY_STOCK":
		actions = []string{Update}
	case "REVOKE_LICENSE", "REVERSE_DISTRIBUTION", "CANCEL_PAYOUT", "REVERSE", "REVOKE_VENDOR_REACH", "REVOKE_DELIVERY_LOCATION", "REVOKE_RETAINED_RETURN_COSTS":
		actions = []string{Delete}
	case "UPDATE", "UPDATE_CASE", "ESCALATE", "RESOLVE", "FREEZE", "VERIFY_FIELD_VISIT", "ORDER_OVERRIDE", "OFFER_TASK", "REASSIGN_TASK", "SUSPEND_RIDER", "SUSPEND_RESTAURANT", "ASSIGN_TERRITORY", "UPDATE_SLA", "CHECKIN_OVERRIDE", "MODERATE", "STATUS_OVERRIDE", "CANCEL", "SLA_OVERRIDE", "DISMISS", "UPDATE_CENTER_RADIUS", "AMEND_PROFIT", "RETRY_PAYOUT", "SET_AUDIENCE_MEMBERS", "RECOMPUTE_AUDIENCE":
		actions = []string{Update}
	default:
		switch {
		case strings.HasPrefix(action, "CREATE_"):
			actions = []string{Create}
		case strings.HasPrefix(action, "UPDATE_"), strings.HasPrefix(action, "REPARENT_"), strings.HasPrefix(action, "ASSIGN_"), strings.HasPrefix(action, "SET_"):
			actions = []string{Update}
		case strings.HasPrefix(action, "DEACTIVATE_"), strings.HasPrefix(action, "REMOVE_"), strings.HasPrefix(action, "DELETE_"):
			actions = []string{Delete}
		default:
			return Requirement{}, false
		}
	}
	return Requirement{section, actions, false}, true
}

func permits(a Access, c adminops.Command, readOnly bool) bool {
	capability, found := domainCapabilities[string(c.Domain)]
	if !found || !a.Capabilities[capability] {
		return false
	}
	if adminops.IsVendorBankReplacement(c) || adminops.IsCarrierConsignmentApproval(c) {
		action := Publish
		if readOnly {
			action = Read
		}
		if !a.Managed || !a.Allows(IntegrationHub, action) {
			return false
		}
	}
	r, found := CommandRequirement(c, readOnly)
	if !found || r.SuperOnly && !a.Super() {
		return false
	}
	for _, action := range r.Actions {
		if !a.Allows(r.Section, action) {
			return false
		}
	}
	return true
}

func sameJSON(a, b []byte) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	return hash(x) == hash(y)
}

func requesterAccess(ctx context.Context, tx pgx.Tx, c adminops.Change) (Access, error) {
	var roles []string
	var tenant, country, subject string
	var raw []byte
	err := tx.QueryRow(ctx, `SELECT tenant_id,country,subject_id,roles,command FROM configuration.admin_authorization_snapshots WHERE change_id=$1`, c.ID).Scan(&tenant, &country, &subject, &roles, &raw)
	if errors.Is(err, pgx.ErrNoRows) {
		a, e := evaluate(ctx, tx, c.TenantID, c.Country, c.RequestedBy, nil)
		if e != nil || !a.Managed {
			return Access{}, ErrForbidden
		}
		return a, nil
	}
	if err != nil {
		return Access{}, err
	}
	expected, _ := json.Marshal(c.Command)
	if tenant != c.TenantID || country != c.Country || subject != c.RequestedBy || !sameJSON(raw, expected) {
		return Access{}, ErrForbidden
	}
	return evaluate(ctx, tx, tenant, country, subject, roles)
}

// Authorize is the adminops live hook. READ reuses only the request-local LIST
// snapshot; every mutation and dispatch obtains a new authoritative decision.
func (s *Service) Authorize(ctx context.Context, phase string, p adminops.Principal, c adminops.Change) (adminops.Principal, error) {
	if !scope(p.TenantID, p.Country) || !identifier(p.SubjectID) {
		return p, adminops.ErrForbidden
	}
	notificationErasure := c.Command.Domain == adminops.DomainPolicy && c.Command.Action == erasurepolicy.EraseNotificationPreferences
	countryErasure := c.Command.Domain == adminops.DomainPolicy && erasurepolicy.IsExecutionAction(c.Command.Action) && !notificationErasure
	if phase == "READ" && p.PolicyEvaluated {
		if notificationErasure && !p.PolicyPermissions["DATA_ERASURE_GLOBAL_READ"] {
			return p, adminops.ErrForbidden
		}
		if countryErasure && !p.PolicyPermissions["DATA_ERASURE_COUNTRY_MANAGED"] {
			return p, adminops.ErrForbidden
		}
		a := Access{Roles: p.Roles, Capabilities: p.Capabilities, Managed: p.PolicyPermissions["COUNTRY_MANAGED"]}
		for _, section := range Sections {
			for _, action := range Actions {
				a.Permissions = append(a.Permissions, Permission{section, action, p.PolicyPermissions[key(section, action)]})
			}
		}
		if !permits(a, c.Command, true) {
			return p, adminops.ErrForbidden
		}
		return p, nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return p, err
	}
	defer tx.Rollback(ctx)
	a, err := evaluate(ctx, tx, p.TenantID, p.Country, p.SubjectID, p.Roles)
	if err != nil {
		return p, err
	}
	if !a.Capabilities["admin.shell.read"] {
		return p, adminops.ErrForbidden
	}
	p.Roles = append([]string{}, a.Roles...)
	p.Capabilities = a.Capabilities
	p.PolicyEvaluated = true
	p.PolicyPermissions = map[string]bool{}
	for _, permission := range a.Permissions {
		p.PolicyPermissions[key(permission.Section, permission.Action)] = permission.Allowed
	}
	p.PolicyPermissions["DATA_ERASURE_COUNTRY_MANAGED"] = a.Managed
	p.PolicyPermissions["COUNTRY_MANAGED"] = a.Managed
	if phase == "LIST" || phase == "AUDIT" {
		if phase == "LIST" && a.Capabilities[CapabilityGlobal] {
			err := allowGlobalErasure(ctx, tx, p.TenantID, p.Country, p.SubjectID, Read)
			if err == nil {
				p.PolicyPermissions["DATA_ERASURE_GLOBAL_READ"] = true
			} else if !errors.Is(err, adminops.ErrForbidden) {
				return p, err
			}
		}
		if phase == "AUDIT" && !a.Allows(AdminToolkit, Read) {
			return p, adminops.ErrForbidden
		}
		return p, tx.Commit(ctx)
	}
	if c.TenantID != p.TenantID || c.Country != p.Country || !identifier(c.ID) {
		return p, adminops.ErrForbidden
	}
	if !permits(a, c.Command, phase == "READ") {
		return p, adminops.ErrForbidden
	}
	if countryErasure && !a.Managed {
		return p, adminops.ErrForbidden
	}
	if notificationErasure && (phase == "READ" || phase == "REJECT" || phase == "APPROVE" || phase == "DISPATCH") {
		action := Read
		if phase != "READ" {
			action = Publish
		}
		if err := allowGlobalErasure(ctx, tx, p.TenantID, p.Country, p.SubjectID, action); err != nil {
			return p, err
		}
	}
	if c.Command.Domain == adminops.DomainPolicy && erasurepolicy.IsAction(c.Command.Action) &&
		(!s.erasureRegistryEnabled || notificationErasure && !s.notificationPreferenceErasureEnabled ||
			c.Command.Action == erasurepolicy.EraseSavedAddresses && !s.savedAddressErasureEnabled ||
			c.Command.Action == erasurepolicy.ErasePrivateMediaVersions && !s.privateMediaErasureEnabled ||
			c.Command.Action == erasurepolicy.EraseReadyIdentityDocuments && (!s.privateMediaErasureEnabled || !s.readyIdentityDocumentErasureEnabled) ||
			c.Command.Action == erasurepolicy.EraseUnusedDeliverySignatures && (!s.privateMediaErasureEnabled || !s.unusedDeliverySignatureErasureEnabled) ||
			c.Command.Action == erasurepolicy.EraseBoundDeliveryPhotos && (!s.privateMediaErasureEnabled || !s.boundDeliveryPhotoErasureEnabled || p.Country != "IN") ||
			c.Command.Action == erasurepolicy.RecoverBoundDeliveryPhotos && (!s.privateMediaErasureEnabled || !s.boundPhotoRecoveryEnabled || p.Country != "IN") ||
			c.Command.Action == erasurepolicy.ReserveUnusedDeliveryPhoto && (!s.privateMediaErasureEnabled || !s.unusedDeliveryPhotoTombstoneEnabled || p.Country != "IN") ||
			c.Command.Action == erasurepolicy.EraseBoundDeliverySignatures && (!s.privateMediaErasureEnabled || !s.boundDeliverySignatureErasureEnabled) ||
			c.Command.Action == erasurepolicy.RecoverBoundDeliverySignatures && (!s.privateMediaErasureEnabled || !s.boundSignatureRecoveryEnabled)) &&
		(phase == "SUBMIT" || phase == "APPROVE" || phase == "DISPATCH") {
		return p, adminops.ErrForbidden
	}
	if phase == "SUBMIT" {
		if c.Command.Domain == adminops.DomainPolicy && erasurepolicy.IsAction(c.Command.Action) {
			payload, e := json.Marshal(c.Command.Payload)
			if e != nil {
				return p, adminops.ErrInvalidRequest
			}
			jurisdiction, e := erasurepolicy.Jurisdiction(erasurepolicy.Scope{TenantID: p.TenantID, IssuingCountry: p.Country}, c.Command.Action, c.Command.TargetID, payload)
			if e != nil {
				return p, adminops.ErrInvalidRequest
			}
			if jurisdiction == erasurepolicy.Global {
				if e = allowGlobalErasure(ctx, tx, p.TenantID, p.Country, p.SubjectID, Publish); e != nil {
					return p, e
				}
			}
		}
		if c.RequestedBy != p.SubjectID {
			return p, adminops.ErrForbidden
		}
		raw, _ := json.Marshal(c.Command)
		_, err = tx.Exec(ctx, `INSERT INTO configuration.admin_authorization_snapshots(change_id,tenant_id,country,subject_id,roles,command,created_at) VALUES($1,$2,$3,$4,$5,$6,$7) ON CONFLICT(change_id) DO NOTHING`, c.ID, c.TenantID, c.Country, p.SubjectID, p.Roles, raw, s.clock().UTC())
		if err != nil {
			return p, err
		}
		if _, err = requesterAccess(ctx, tx, c); err != nil {
			return p, err
		}
	} else if phase == "APPROVE" || phase == "DISPATCH" {
		requester, e := requesterAccess(ctx, tx, c)
		if e != nil {
			return p, e
		}
		if !permits(requester, c.Command, false) {
			return p, adminops.ErrForbidden
		}
	} else if phase != "REJECT" && phase != "READ" {
		return p, adminops.ErrForbidden
	}
	return p, tx.Commit(ctx)
}

func authorizeMutation(ctx context.Context, tx pgx.Tx, a Authorization, action, target string, raw []byte) error {
	var commandJSON []byte
	err := tx.QueryRow(ctx, `SELECT command FROM configuration.admin_authorization_snapshots WHERE change_id=$1 AND tenant_id=$2 AND country=$3 AND subject_id=$4`, a.ChangeID, a.TenantID, a.Country, a.RequestedBy).Scan(&commandJSON)
	if err != nil {
		return ErrForbidden
	}
	var command adminops.Command
	if json.Unmarshal(commandJSON, &command) != nil {
		return ErrForbidden
	}
	expected, _ := json.Marshal(command.Payload)
	if command.Domain != adminops.DomainPolicy || command.Action != action || command.TargetID != target || command.Reason != a.Reason || !sameJSON(expected, raw) {
		return ErrForbidden
	}
	c := adminops.Change{ID: a.ChangeID, TenantID: a.TenantID, Country: a.Country, RequestedBy: a.RequestedBy, Command: command}
	requester, err := requesterAccess(ctx, tx, c)
	if err != nil {
		return err
	}
	approver, err := evaluate(ctx, tx, a.TenantID, a.Country, a.ApprovedBy, a.ApprovedRoles)
	if err != nil {
		return err
	}
	if !requester.Super() || !approver.Super() {
		return ErrForbidden
	}
	return nil
}

type Executor struct {
	service  *Service
	fallback adminops.Executor
}

func NewExecutor(service *Service, fallback adminops.Executor) (*Executor, error) {
	if service == nil || fallback == nil {
		return nil, ErrInvalid
	}
	return &Executor{service, fallback}, nil
}
func (e *Executor) Execute(p adminops.Principal, c adminops.Change) error {
	if c.Command.Domain != adminops.DomainPolicy || c.Command.Action != SetPermission && c.Command.Action != SetAdminRoles {
		return e.fallback.Execute(p, c)
	}
	if p.TenantID != c.TenantID || p.Country != c.Country || p.SubjectID == c.RequestedBy || c.Status != adminops.StatusPending {
		return adminops.ErrForbidden
	}
	mfa := false
	for _, method := range p.AuthMethods {
		if method == "webauthn" || method == "totp" || method == "mfa" {
			mfa = true
		}
	}
	age := e.service.clock().UTC().Sub(p.AuthenticatedAt.UTC())
	if !mfa || age < -time.Minute || age > 5*time.Minute {
		return adminops.ErrFreshMFARequired
	}
	raw, err := json.Marshal(c.Command.Payload)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return e.service.Apply(ctx, Authorization{TenantID: p.TenantID, Country: p.Country, ChangeID: c.ID, RequestedBy: c.RequestedBy, ApprovedBy: p.SubjectID, ApprovedRoles: p.Roles, Reason: c.Command.Reason}, c.Command.Action, c.Command.TargetID, raw)
}
