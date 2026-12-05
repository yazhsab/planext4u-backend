package adminpolicy

import "sort"

func contains(values []string, value string) bool {
	for _, v := range values {
		if v == value {
			return true
		}
	}
	return false
}
func validRole(role string) bool { return contains(Roles, role) }
func knownRole(role string) bool {
	return validRole(role) || role == "COUNTRY_ADMIN" || role == "SUPPORT_ADMIN" || role == "AUDITOR"
}
func key(section, action string) string { return section + ":" + action }
func canonical(role string) string {
	if role == "COUNTRY_ADMIN" {
		return TenantAdmin
	}
	if role == "AUDITOR" {
		return Viewer
	}
	return role
}

func roleDefaults(role string, managed bool) map[string]bool {
	result := map[string]bool{}
	grant := func(sections []string, actions ...string) {
		for _, s := range sections {
			for _, a := range actions {
				result[key(s, a)] = true
			}
		}
	}
	all := func(sections ...string) { grant(sections, Actions...) }
	switch role {
	case SuperAdmin, "COUNTRY_ADMIN", TenantAdmin:
		all(Sections...)
	case PlatformAdmin:
		all(Settings, FoundationTools, ProgramSetup, ExperienceStudio)
		grant([]string{IntegrationHub}, Read, Update)
		grant([]string{AdminToolkit}, Read)
	case ProgramAdmin:
		all(ProgramSetup, MembershipTiering)
		grant([]string{PartnerHub, AdminToolkit}, Read)
	case ContentAdmin:
		all(ExperienceStudio)
		grant([]string{PartnerHub, Communications}, Read)
		if !managed {
			all(PartnerHub, ProgramSetup, Communications, FoundationTools)
			grant([]string{AdminToolkit}, Read)
		}
	case PromotionManager:
		all(Communications)
		grant([]string{ProgramSetup, PartnerHub, AdminToolkit}, Read)
	case ParticipantAdmin:
		all(PartnerHub)
		grant([]string{ProgramSetup, AdminToolkit}, Read)
	case Viewer:
		grant([]string{AdminToolkit, FoundationTools}, Read)
	case "SUPPORT_ADMIN":
		grant([]string{Communications}, Read, Update)
		grant([]string{AdminToolkit}, Read)
	case "AUDITOR":
		grant([]string{AdminToolkit, FoundationTools}, Read)
	}
	return result
}

var domainCapabilities = map[string]string{
	"CATALOG": "admin.catalog.manage", "ORDER": "admin.order.manage", "PAYMENT": "admin.payment.manage", "WALLET": "admin.wallet.manage", "CAMPAIGN": "admin.campaign.manage", "CMS": "admin.config.manage", "SUPPORT": "admin.support.manage", "REPORTING": "admin.reporting.export", "SUPPLY": "admin.supply.manage", "RESTAURANT": "admin.restaurant.manage", "DISPATCH": "admin.dispatch.manage", "SETTLEMENT": "admin.settlement.manage", "FRANCHISE": "admin.franchise.manage", "CONTENT": "admin.content.manage", "POLICY": "admin.policy.manage", "COUNTRY": "admin.country.manage", "EMERGENCY": "admin.emergency.manage", "INTELLIGENCE": "admin.intelligence.manage",
}

// Legacy sessions retain their former capability ceiling. A managed binding is
// the explicit opt-in to the PRD role defaults; tombstones never fall back.
func legacyCapability(role, capability string, managed bool) bool {
	if role == SuperAdmin || role == "COUNTRY_ADMIN" {
		return true
	}
	if role == ContentAdmin && !managed {
		return contains([]string{"admin.shell.read", "admin.operations.read", "admin.catalog.manage", "admin.campaign.manage", "admin.content.manage", "admin.config.manage", "admin.governance.read", "admin.reporting.read", "admin.policy.manage", "admin.intelligence.manage"}, capability)
	}
	if role == "SUPPORT_ADMIN" {
		return contains([]string{"admin.shell.read", "admin.operations.read", "admin.support.manage"}, capability)
	}
	if role == "AUDITOR" {
		return contains([]string{"admin.shell.read", "admin.operations.read", "admin.audit.read", "admin.reporting.read", "admin.reporting.export", "admin.governance.read"}, capability)
	}
	return validRole(role)
}

func domainSections(domain string) []string {
	switch domain {
	case "CATALOG", "SUPPLY", "RESTAURANT", "DISPATCH":
		return []string{PartnerHub}
	case "FRANCHISE":
		return []string{PartnerHub, IntegrationHub}
	case "PAYMENT", "SETTLEMENT":
		return []string{IntegrationHub}
	case "WALLET":
		return []string{MembershipTiering}
	case "CAMPAIGN", "SUPPORT":
		return []string{Communications}
	case "CMS", "CONTENT":
		return []string{ExperienceStudio}
	case "POLICY":
		return []string{ProgramSetup, Settings, PartnerHub}
	case "COUNTRY":
		return []string{Settings, FoundationTools}
	case "INTELLIGENCE":
		return []string{FoundationTools}
	default:
		return []string{AdminToolkit}
	}
}

func anyPermission(values map[string]bool, sections []string) bool {
	for _, s := range sections {
		for _, action := range Actions {
			if values[key(s, action)] {
				return true
			}
		}
	}
	return false
}

func compose(roles []string, managed bool, global, local []Cell, revision, globalRevision int64) Access {
	a := Access{Roles: append([]string{}, roles...), Managed: managed, Revision: revision, GlobalRevision: globalRevision, Permissions: []Permission{}, Capabilities: map[string]bool{}}
	permission := map[string]bool{}
	for _, role := range roles {
		if !knownRole(role) {
			continue
		}
		values := roleDefaults(role, managed)
		for _, set := range [][]Cell{global, local} {
			for _, cell := range set {
				if cell.Role == canonical(role) {
					values[key(cell.Section, cell.Action)] = cell.Allowed
				}
			}
		}
		if role == SuperAdmin {
			for _, s := range Sections {
				for _, act := range Actions {
					values[key(s, act)] = true
				}
			}
		}
		if role == Viewer || role == "AUDITOR" {
			for _, s := range Sections {
				for _, act := range []string{Create, Update, Delete, Publish} {
					values[key(s, act)] = false
				}
			}
		}
		for k, allowed := range values {
			if allowed {
				permission[k] = true
			}
		}
		a.Capabilities["admin.shell.read"] = true
		if anyPermission(values, Sections) && legacyCapability(role, "admin.operations.read", managed) {
			a.Capabilities["admin.operations.read"] = true
		}
		for domain, capability := range domainCapabilities {
			if legacyCapability(role, capability, managed) && anyPermission(values, domainSections(domain)) {
				a.Capabilities[capability] = true
			}
		}
		if values[key(AdminToolkit, Read)] && legacyCapability(role, "admin.audit.read", managed) {
			a.Capabilities["admin.audit.read"] = true
		}
		if values[key(AdminToolkit, Read)] && legacyCapability(role, "admin.reporting.read", managed) {
			a.Capabilities["admin.reporting.read"] = true
		}
		if values[key(FoundationTools, Read)] && legacyCapability(role, "admin.governance.read", managed) {
			a.Capabilities["admin.governance.read"] = true
		}
		if role == SuperAdmin {
			a.Capabilities[CapabilityAccess] = true
			a.Capabilities[CapabilityGlobal] = true
		}
	}
	for _, section := range Sections {
		for _, action := range Actions {
			a.Permissions = append(a.Permissions, Permission{Section: section, Action: action, Allowed: permission[key(section, action)]})
		}
	}
	sort.Strings(a.Roles)
	return a
}

func DefaultAccess(roles []string, managed bool) Access {
	return compose(roles, managed, nil, nil, 0, 0)
}
