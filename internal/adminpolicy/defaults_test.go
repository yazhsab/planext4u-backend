package adminpolicy

import (
	"testing"

	"github.com/yazhsab/planext4u-backend/internal/adminops"
)

func TestEightRoleDefaultsKeepViewerReadOnlyAndGlobalAuthorityExclusive(t *testing.T) {
	if len(Roles) != 8 || len(Sections) != 9 || len(Actions) != 5 {
		t.Fatal("PRD matrix dimensions changed")
	}
	for _, role := range Roles {
		a := DefaultAccess([]string{role}, true)
		if len(a.Permissions) != 45 || !a.Capabilities["admin.shell.read"] {
			t.Fatal(role, a)
		}
		if a.Capabilities[CapabilityGlobal] != (role == SuperAdmin) || a.Capabilities[CapabilityAccess] != (role == SuperAdmin) {
			t.Fatal("global authority escaped SuperAdmin", role, a.Capabilities)
		}
		if role == Viewer {
			for _, p := range a.Permissions {
				if p.Action != Read && p.Allowed {
					t.Fatal("Viewer can mutate", p)
				}
			}
		}
	}
	// Even a malformed stored grant cannot turn a Viewer into a publisher.
	a := compose([]string{Viewer}, true, []Cell{{Viewer, IntegrationHub, Publish, true}, {Viewer, IntegrationHub, Create, true}}, nil, 1, 1)
	if a.Allows(IntegrationHub, Create) || a.Allows(IntegrationHub, Publish) || a.Capabilities[CapabilityGlobal] {
		t.Fatal(a)
	}
	if DefaultAccess([]string{"NATIONAL_HEAD"}, true).Capabilities["admin.shell.read"] {
		t.Fatal("reporting title conferred application authority")
	}
}

func TestLegacySessionCeilingsDoNotSilentlyBroaden(t *testing.T) {
	support := DefaultAccess([]string{"SUPPORT_ADMIN"}, false)
	if !support.Capabilities["admin.support.manage"] || support.Capabilities["admin.campaign.manage"] || support.Capabilities["admin.franchise.manage"] {
		t.Fatal(support.Capabilities)
	}
	auditor := DefaultAccess([]string{"AUDITOR"}, false)
	if !auditor.Capabilities["admin.reporting.export"] || auditor.Capabilities["admin.franchise.manage"] || auditor.Capabilities[CapabilityGlobal] {
		t.Fatal(auditor.Capabilities)
	}
	oldContent, newContent := DefaultAccess([]string{ContentAdmin}, false), DefaultAccess([]string{ContentAdmin}, true)
	command := adminops.Command{Domain: adminops.DomainCatalog, Action: "UPSERT"}
	if !permits(oldContent, command, false) || permits(newContent, command, false) {
		t.Fatal("managed content role did not opt into narrower PRD defaults")
	}
	if permits(auditor, adminops.Command{Domain: adminops.DomainReporting, Action: "EXPORT"}, false) == false {
		t.Fatal("legacy masked export no longer readable")
	}
}

func TestSectionActionsSeparateMoneyFromPartnerOnboarding(t *testing.T) {
	participant := DefaultAccess([]string{ParticipantAdmin}, true)
	participantOnly := compose([]string{ParticipantAdmin}, true, nil, []Cell{{ParticipantAdmin, ProgramSetup, Read, false}}, 1, 0)
	if !permits(participantOnly, adminops.Command{Domain: adminops.DomainPolicy, Action: "UPDATE_PARTICIPANT"}, false) {
		t.Fatal("unrelated Program Setup read controlled Partner Hub authority")
	}
	if !permits(participant, adminops.Command{Domain: adminops.DomainFranchise, Action: "CREATE_CENTER"}, false) {
		t.Fatal("partner setup denied")
	}
	if permits(participant, adminops.Command{Domain: adminops.DomainFranchise, Action: "REQUEST_PAYOUT"}, false) {
		t.Fatal("onboarding rights granted a bank payout")
	}
	viewer := compose([]string{Viewer}, true, nil, []Cell{{Viewer, IntegrationHub, Read, true}, {Viewer, ExperienceStudio, Read, true}}, 0, 0)
	if !viewer.AllowsHTTP("GET", "/admin/api/v1/franchise") || viewer.AllowsHTTP("PUT", "/admin/api/v1/cms/workspace/draft") {
		t.Fatal("read/direct-write boundary failed")
	}
	if permits(viewer, adminops.Command{Domain: adminops.DomainFranchise, Action: "REQUEST_PAYOUT"}, false) {
		t.Fatal("read access could move money")
	}
	if !viewer.AllowsHTTP("POST", "/admin/api/v1/reports/summary/exports") {
		t.Fatal("read-only masked export blocked")
	}
	for _, test := range []struct {
		domain                    adminops.Domain
		action, section, required string
	}{
		{adminops.DomainFranchise, "REQUEST_PAYOUT", IntegrationHub, Create}, {adminops.DomainFranchise, "CREATE_CENTER", PartnerHub, Create},
		{adminops.DomainFranchise, "APPROVE_RETAINED_RETURN_COSTS", IntegrationHub, Publish}, {adminops.DomainFranchise, "REVOKE_RETAINED_RETURN_COSTS", IntegrationHub, Delete},
		{adminops.DomainCountry, "CREATE_GEOGRAPHY", FoundationTools, Create}, {adminops.DomainCountry, "UPDATE", Settings, Update},
		{adminops.DomainCountry, "ASSIGN_REPORTING_MEMBER", FoundationTools, Create}, {adminops.DomainCountry, "END_REPORTING_MEMBER", FoundationTools, Update}, {adminops.DomainCountry, "REPARENT_REPORTING_NODE", FoundationTools, Update},
		{adminops.DomainWallet, "ADJUST", MembershipTiering, Create}, {adminops.DomainReporting, "EXPORT", AdminToolkit, Read},
		{adminops.DomainSettlement, "PUBLISH_SUPPLIER_SETTLEMENT_POLICY", IntegrationHub, Publish}, {adminops.DomainSettlement, "SET_QCOMMERCE_DISPATCH_POLICY", IntegrationHub, Publish},
		{adminops.DomainCountry, "RECONCILE_FACILITY_STOCK", FoundationTools, Publish},
		{adminops.DomainPolicy, "PUBLISH_REGISTRATION_REWARD_POLICY", ProgramSetup, Publish},
		{adminops.DomainPolicy, "SET_SOCIAL_REWARD_POLICY", ProgramSetup, Publish},
	} {
		r, ok := CommandRequirement(adminops.Command{Domain: test.domain, Action: test.action}, false)
		if !ok || r.Section != test.section || len(r.Actions) != 1 || r.Actions[0] != test.required {
			t.Fatal(test, r)
		}
	}
}

func TestFinancialAndAreaReadsUseTheirOwnLiveSections(t *testing.T) {
	a := Access{Permissions: []Permission{{IntegrationHub, Read, true}}, Capabilities: map[string]bool{"admin.settlement.manage": true, "admin.country.manage": true}}
	for _, path := range []string{"/admin/api/v1/settlements/payouts", "/admin/api/v1/settlements/supplier-policies", "/admin/api/v1/settlements/delivery-policy"} {
		if !a.AllowsHTTP("GET", path) {
			t.Fatal("financial read mapped to unrelated section", path)
		}
		if a.AllowsHTTP("POST", path) {
			t.Fatal("read grant allowed direct write", path)
		}
	}
	if !a.AllowsPage("/settlements") || a.AllowsPage("/classified-areas") || a.AllowsHTTP("GET", "/admin/api/v1/classified-geography/areas") {
		t.Fatal("read-section boundary leaked", a)
	}
	a.Permissions = []Permission{{FoundationTools, Read, true}}
	if a.AllowsHTTP("GET", "/admin/api/v1/settlements/payouts") || !a.AllowsPage("/classified-areas") || !a.AllowsHTTP("GET", "/admin/api/v1/classified-geography/options") {
		t.Fatal("foundation read mapped to financial authority", a)
	}
}

func TestBoundSignatureRecoveryStatusRequiresManagedProgramRead(t *testing.T) {
	const path = "/admin/api/v1/policies/data-erasure/bound-signature-recoveries/change-audit"
	access := Access{Managed: true, Permissions: []Permission{{ProgramSetup, Read, true}}}
	if !access.AllowsHTTP("GET", path) || !access.AllowsHTTP("HEAD", path) || access.AllowsHTTP("POST", path) {
		t.Fatal("recovery status must remain a managed Program Setup read")
	}
	access.Managed = false
	if access.AllowsHTTP("GET", path) {
		t.Fatal("unmanaged access could read recovery status")
	}
	access.Managed = true
	access.Permissions = []Permission{{IntegrationHub, Read, true}, {ProgramSetup, Publish, true}}
	if access.AllowsHTTP("GET", path) {
		t.Fatal("unrelated permissions could read recovery status")
	}
}

func TestBoundPhotoRecoveryStatusRequiresManagedProgramRead(t *testing.T) {
	const path = "/admin/api/v1/policies/data-erasure/bound-photo-recoveries/change-audit"
	for _, tc := range []struct {
		name   string
		access Access
		read   bool
	}{
		{"managed program reader", Access{Managed: true, Permissions: []Permission{{ProgramSetup, Read, true}}}, true},
		{"unmanaged reader", Access{Permissions: []Permission{{ProgramSetup, Read, true}}}, false},
		{"unrelated reader", Access{Managed: true, Permissions: []Permission{{IntegrationHub, Read, true}}}, false},
		{"publish only", Access{Managed: true, Permissions: []Permission{{ProgramSetup, Publish, true}}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, method := range []string{"GET", "HEAD", "POST", "PUT", "DELETE"} {
				want := tc.read && (method == "GET" || method == "HEAD")
				if got := tc.access.AllowsHTTP(method, path); got != want {
					t.Fatalf("%s recovery status allowed=%t; want %t", method, got, want)
				}
			}
		})
	}
}
