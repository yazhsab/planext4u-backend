package adminpolicy

import "strings"

func (a Access) anyRead() bool {
	for _, s := range Sections {
		if a.Allows(s, Read) {
			return true
		}
	}
	return false
}

// AllowsHTTP is the read/direct-write guard. Generic governed operations are
// subsequently checked against their decoded domain/action by Authorize.
func (a Access) AllowsHTTP(method, path string) bool {
	if path == "/admin/api/v1/session" || path == "/admin/api/v1/session/country" {
		return a.Capabilities["admin.shell.read"]
	}
	if strings.HasPrefix(path, "/admin/api/v1/operations") {
		return a.Capabilities["admin.operations.read"]
	}
	if path == "/admin/api/v1/advertising/reports/import" {
		return method == "POST" && a.Allows(ProgramSetup, Publish)
	}
	if strings.HasPrefix(path, "/admin/api/v1/advertising") {
		return (method == "GET" || method == "HEAD") && a.Allows(ProgramSetup, Read)
	}
	section := AdminToolkit
	switch {
	case path == "/admin/api/v1/vendor-bank-replacement-requests",
		strings.HasPrefix(path, "/admin/api/v1/vendor-bank-replacement-requests/"):
		return (method == "GET" || method == "HEAD") && a.Managed && a.Allows(PartnerHub, Read) && a.Allows(IntegrationHub, Read)
	case path == "/admin/api/v1/promotions" || strings.HasPrefix(path, "/admin/api/v1/promotions/"):
		return (method == "GET" || method == "HEAD") && a.Allows(Communications, Read)
	case strings.HasPrefix(path, "/admin/api/v1/franchise"), strings.HasPrefix(path, "/admin/api/v1/settlements"):
		section = IntegrationHub
	case strings.HasPrefix(path, "/admin/api/v1/cms/"):
		section = ExperienceStudio
	case strings.HasPrefix(path, "/admin/api/v1/support/"):
		section = Communications
	case strings.HasPrefix(path, "/admin/api/v1/governance"), strings.HasPrefix(path, "/admin/api/v1/organization"), strings.HasPrefix(path, "/admin/api/v1/classified-geography"):
		section = FoundationTools
	case strings.HasPrefix(path, "/admin/api/v1/participants"):
		section = PartnerHub
	case strings.HasPrefix(path, "/admin/api/v1/audiences"):
		section = ProgramSetup
	case path == "/admin/api/v1/policies/data-erasure/preview":
		return method == "POST" && a.Allows(ProgramSetup, Read)
	case strings.HasPrefix(path, "/admin/api/v1/policies/data-erasure/media-jobs/"),
		strings.HasPrefix(path, "/admin/api/v1/policies/data-erasure/unused-photo-tombstones/"),
		strings.HasPrefix(path, "/admin/api/v1/policies/data-erasure/bound-photo-jobs/"),
		strings.HasPrefix(path, "/admin/api/v1/policies/data-erasure/bound-photo-recoveries/"),
		strings.HasPrefix(path, "/admin/api/v1/policies/data-erasure/unused-signature-jobs/"),
		strings.HasPrefix(path, "/admin/api/v1/policies/data-erasure/bound-signature-jobs/"),
		strings.HasPrefix(path, "/admin/api/v1/policies/data-erasure/bound-signature-recoveries/"),
		strings.HasPrefix(path, "/admin/api/v1/policies/data-erasure/address-receipts/"):
		return (method == "GET" || method == "HEAD") && a.Managed && a.Allows(ProgramSetup, Read)
	case path == "/admin/api/v1/policies/registration-rewards", path == "/admin/api/v1/policies/social-rewards", path == "/admin/api/v1/policies/data-erasure":
		// Policy writes use the independently approved operations boundary.
		return (method == "GET" || method == "HEAD") && a.Allows(ProgramSetup, Read)
	case strings.HasPrefix(path, "/admin/api/v1/access"):
		section = Settings
	case strings.HasPrefix(path, "/admin/api/v1/audit/"), strings.HasPrefix(path, "/admin/api/v1/reports"), strings.HasPrefix(path, "/admin/api/v1/report-exports/"):
		section = AdminToolkit
	default:
		return false
	}
	if method == "GET" || method == "HEAD" {
		return a.Allows(section, Read)
	}
	if method == "POST" && strings.HasPrefix(path, "/admin/api/v1/reports/") && strings.HasSuffix(path, "/exports") {
		return a.Allows(section, Read)
	}
	if method == "PUT" {
		return a.Allows(section, Create) && a.Allows(section, Update)
	}
	if method == "POST" {
		return a.Allows(section, Create)
	}
	if method == "PATCH" {
		return a.Allows(section, Update)
	}
	if method == "DELETE" {
		return a.Allows(section, Delete)
	}
	return false
}

func (a Access) AllowsPage(path string) bool {
	switch path {
	case "/":
		return a.Capabilities["admin.shell.read"]
	case "/operations":
		return a.Capabilities["admin.operations.read"]
	case "/governance":
		return a.Allows(FoundationTools, Read) && a.Capabilities["admin.governance.read"]
	case "/franchise", "/franchise/retained-returns":
		return a.Allows(IntegrationHub, Read) && a.Capabilities["admin.franchise.manage"]
	case "/settlements", "/settlements/supplier-policies", "/settlements/delivery-policy":
		return a.Allows(IntegrationHub, Read) && a.Capabilities["admin.settlement.manage"]
	case "/cms":
		return a.Allows(ExperienceStudio, Read) && a.Capabilities["admin.config.manage"]
	case "/support", "/support/email-deliveries", "/support/email-templates", "/support/broadcasts":
		return a.Allows(Communications, Read) && a.Capabilities["admin.support.manage"]
	case "/audit":
		return a.Allows(AdminToolkit, Read) && a.Capabilities["admin.audit.read"]
	case "/organization", "/classified-areas":
		return a.Allows(FoundationTools, Read) && a.Capabilities["admin.country.manage"]
	case "/access":
		return a.Super() && a.Allows(Settings, Read)
	case "/promotions":
		return a.Allows(Communications, Read)
	case "/participants":
		return a.Allows(PartnerHub, Read)
	case "/audiences", "/reward-programs", "/advertising", "/data-erasure":
		return a.Allows(ProgramSetup, Read)
	default:
		return false
	}
}
