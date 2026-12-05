package adminpolicy

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
)

func TestVendorBankReplacementRequiresBothManagedSections(t *testing.T) {
	command := adminops.Command{Domain: adminops.DomainPolicy, Action: adminops.ActionReplaceVendorBank}
	const path = "/admin/api/v1/vendor-bank-replacement-requests"
	for _, test := range []struct {
		name                        string
		managed, capability         bool
		permissions                 []Permission
		mayReadHTTP, mayRead, write bool
	}{
		{"both sections read only", true, true, []Permission{{PartnerHub, Read, true}, {IntegrationHub, Read, true}}, true, true, false},
		{"partner read alone", true, true, []Permission{{PartnerHub, Read, true}}, false, false, false},
		{"finance read alone", true, true, []Permission{{IntegrationHub, Read, true}}, false, false, false},
		{"both sections publish only", true, true, []Permission{{PartnerHub, Publish, true}, {IntegrationHub, Publish, true}}, false, false, true},
		{"mixed section actions", true, true, []Permission{{PartnerHub, Publish, true}, {IntegrationHub, Read, true}}, false, false, false},
		{"managed country required", false, true, []Permission{{PartnerHub, Read, true}, {IntegrationHub, Read, true}, {PartnerHub, Publish, true}, {IntegrationHub, Publish, true}}, false, false, false},
		{"policy capability required by operation", true, false, []Permission{{PartnerHub, Read, true}, {IntegrationHub, Read, true}, {PartnerHub, Publish, true}, {IntegrationHub, Publish, true}}, true, false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			access := Access{Managed: test.managed, Capabilities: map[string]bool{adminops.CapabilityPolicy: test.capability}, Permissions: test.permissions}
			for _, endpoint := range []string{path, path + "/11111111-1111-4111-8111-111111111111"} {
				if access.AllowsHTTP(http.MethodGet, endpoint) != test.mayReadHTTP || access.AllowsHTTP(http.MethodHead, endpoint) != test.mayReadHTTP ||
					access.AllowsHTTP(http.MethodPost, endpoint) || access.AllowsHTTP(http.MethodPut, endpoint) {
					t.Fatalf("bank HTTP permissions escaped their managed read scope for %s", endpoint)
				}
			}
			if permits(access, command, true) != test.mayRead || permits(access, command, false) != test.write {
				t.Fatal("bank permissions escaped their managed read and publication scopes")
			}
			principal := adminops.Principal{TenantID: "tenant-1", Country: "IN", SubjectID: "administrator",
				PolicyEvaluated: true, Capabilities: access.Capabilities, PolicyPermissions: map[string]bool{"COUNTRY_MANAGED": access.Managed}}
			for _, permission := range access.Permissions {
				principal.PolicyPermissions[key(permission.Section, permission.Action)] = permission.Allowed
			}
			if _, err := (&Service{}).Authorize(t.Context(), "READ", principal, adminops.Change{TenantID: principal.TenantID,
				Country: principal.Country, Command: command}); (err == nil) != test.mayRead {
				t.Fatalf("cached operation list permission disagreed with the request-local policy: %v", err)
			}
		})
	}
}

type vendorBankPolicyProbeTx struct {
	pgx.Tx
	calls int
	err   error
}

func (tx *vendorBankPolicyProbeTx) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	tx.calls++
	return pgconn.CommandTag{}, tx.err
}

func TestVendorBankApprovalRejectsScopeAndActorMismatchesBeforeOwnerTransaction(t *testing.T) {
	principal := adminops.Principal{TenantID: "tenant-1", Country: "IN", SubjectID: "reviewer"}
	change := adminops.Change{TenantID: "tenant-1", Country: "IN", RequestedBy: "requester", Status: adminops.StatusPending,
		Command: adminops.Command{Domain: adminops.DomainPolicy, Action: adminops.ActionReplaceVendorBank, TargetID: "vendor"}}
	service := &Service{}
	for _, test := range []struct {
		name   string
		mutate func(*adminops.Principal, *adminops.Change)
	}{
		{"different tenant", func(_ *adminops.Principal, c *adminops.Change) { c.TenantID = "tenant-2" }},
		{"different country", func(_ *adminops.Principal, c *adminops.Change) { c.Country = "NG" }},
		{"unsupported matching country", func(p *adminops.Principal, c *adminops.Change) { p.Country, c.Country = "NG", "NG" }},
		{"requester approval", func(p *adminops.Principal, c *adminops.Change) { p.SubjectID = c.RequestedBy }},
		{"vendor approval", func(p *adminops.Principal, c *adminops.Change) { p.SubjectID = c.Command.TargetID }},
		{"vendor request", func(_ *adminops.Principal, c *adminops.Change) { c.RequestedBy = c.Command.TargetID }},
		{"already executed", func(_ *adminops.Principal, c *adminops.Change) { c.Status = adminops.StatusExecuted }},
		{"different domain", func(_ *adminops.Principal, c *adminops.Change) { c.Command.Domain = adminops.DomainSupply }},
	} {
		t.Run(test.name, func(t *testing.T) {
			p, c := principal, change
			test.mutate(&p, &c)
			tx := &vendorBankPolicyProbeTx{err: errors.New("unexpected policy lookup")}
			if err := service.AuthorizeVendorBankReplacement(t.Context(), tx, p, c); !errors.Is(err, adminops.ErrForbidden) || tx.calls != 0 {
				t.Fatalf("invalid approval reached the live policy transaction: %v", err)
			}
		})
	}
	tx := &vendorBankPolicyProbeTx{err: errors.New("synthetic transaction failure")}
	if err := service.AuthorizeVendorBankReplacement(t.Context(), tx, principal, change); !errors.Is(err, tx.err) || tx.calls != 1 {
		t.Fatalf("valid input did not enter the live policy lock: %v", err)
	}
}
