package adminshell

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/commercialgeo"
	"github.com/yazhsab/planext4u-backend/internal/franchisepayout"
	"github.com/yazhsab/planext4u-backend/internal/fulfillment"
	"github.com/yazhsab/planext4u-backend/internal/organization"
	"github.com/yazhsab/planext4u-backend/internal/participants"
	"github.com/yazhsab/planext4u-backend/internal/supplierterms"
)

type operationalReadSpy struct {
	tenant, country, id, cursor string
	calls, limit                int
	err                         error
}

func (s *operationalReadSpy) record(tenant, country string) {
	s.tenant = tenant
	s.country = country
	s.calls++
}

type organizationReadSpy struct{ *operationalReadSpy }

func (s organizationReadSpy) Workspace(_ context.Context, tenant, country string) (organization.Workspace, error) {
	s.record(tenant, country)
	return organization.Workspace{Country: country, Geography: []organization.Geography{}, ReportingNodes: []organization.ReportingNode{}, Members: []organization.Membership{}, RoleDefinitions: organization.RoleDefinitions()}, s.err
}

type commercialReadSpy struct{ *operationalReadSpy }

func (s commercialReadSpy) Workspace(_ context.Context, tenant, country string) (commercialgeo.Workspace, error) {
	s.record(tenant, country)
	return commercialgeo.Workspace{Country: country}, s.err
}
func (s commercialReadSpy) LookupVendorSource(_ context.Context, tenant, country, id string) (commercialgeo.VendorSource, error) {
	s.record(tenant, country)
	s.id = id
	return commercialgeo.VendorSource{VendorID: id, ApplicationRevision: 3}, s.err
}
func (s commercialReadSpy) LookupDeliverySource(_ context.Context, tenant, country, id string) (commercialgeo.DeliverySource, error) {
	s.record(tenant, country)
	s.id = id
	return commercialgeo.DeliverySource{AddressID: id, CustomerID: "scoped-customer", AddressRevision: 7}, s.err
}

type payoutReadSpy struct{ *operationalReadSpy }

func (s payoutReadSpy) Workspace(_ context.Context, tenant, country string) (franchisepayout.Workspace, error) {
	s.record(tenant, country)
	return franchisepayout.Workspace{Accounts: []franchisepayout.Account{}, Payouts: []franchisepayout.Payout{}}, s.err
}

type participantReadSpy struct{ *operationalReadSpy }

type supplierReadSpy struct{ *operationalReadSpy }

func (s supplierReadSpy) Workspace(_ context.Context, tenant, country string) (supplierterms.Workspace, error) {
	s.record(tenant, country)
	return supplierterms.Workspace{Country: country, Policies: []supplierterms.Policy{}, UnavailableSources: []string{"FOOD", "BOOKING"}}, s.err
}

type settlementReadSpy struct{ *operationalReadSpy }

func (s settlementReadSpy) PayoutWorkspace(_ context.Context, tenant, country, cursor string, limit int) (fulfillment.PayoutPage, error) {
	s.record(tenant, country)
	s.cursor, s.limit = cursor, limit
	return fulfillment.PayoutPage{Items: []fulfillment.Payout{}}, s.err
}
func (s settlementReadSpy) GetPayout(_ context.Context, tenant, country, id string) (fulfillment.Payout, error) {
	s.record(tenant, country)
	s.id = id
	return fulfillment.Payout{}, s.err
}

func (s participantReadSpy) List(_ context.Context, tenant, country, cursor string, limit int) (participants.Workspace, error) {
	s.record(tenant, country)
	s.cursor = cursor
	s.limit = limit
	return participants.Workspace{Country: country, Items: []participants.Profile{}, Roles: participants.Roles, Statuses: participants.Statuses}, s.err
}
func (s participantReadSpy) History(_ context.Context, tenant, country, id string) ([]participants.Event, error) {
	s.record(tenant, country)
	s.id = id
	return []participants.Event{}, s.err
}

func TestOperationalReadRoutesUseServerScopeAndMFA(t *testing.T) {
	for _, path := range []string{"/admin/api/v1/organization", "/admin/api/v1/organization/commercial-geography", "/admin/api/v1/organization/commercial-geography/vendors/vendor-1", "/admin/api/v1/organization/commercial-geography/addresses/address-1", "/admin/api/v1/participants", "/admin/api/v1/participants/member-1/history", "/admin/api/v1/franchise/payouts", "/admin/api/v1/settlements/payouts", "/admin/api/v1/settlements/payouts/payout-1", "/admin/api/v1/settlements/supplier-policies"} {
		t.Run(path, func(t *testing.T) {
			store, _ := NewMemorySessionStore(func() time.Time { return testNow })
			spy := &operationalReadSpy{}
			h := &Handler{sessions: store, clock: func() time.Time { return testNow }, requireMFA: true, organizationService: organizationReadSpy{spy}, commercialGeography: commercialReadSpy{spy}, participants: participantReadSpy{spy}, franchisePayouts: payoutReadSpy{spy}}
			h.settlements = settlementReadSpy{spy}
			h.supplierPolicies = supplierReadSpy{spy}
			mux := http.NewServeMux()
			mux.HandleFunc("GET /admin/api/v1/organization", h.organizationWorkspace)
			mux.HandleFunc("GET /admin/api/v1/organization/commercial-geography", h.commercialGeoWorkspace)
			mux.HandleFunc("GET /admin/api/v1/organization/commercial-geography/vendors/{vendor_id}", h.commercialGeoSource)
			mux.HandleFunc("GET /admin/api/v1/organization/commercial-geography/addresses/{address_id}", h.commercialGeoSource)
			mux.HandleFunc("GET /admin/api/v1/participants", h.participantsWorkspace)
			mux.HandleFunc("GET /admin/api/v1/participants/{identity_id}/history", h.participantHistory)
			mux.HandleFunc("GET /admin/api/v1/franchise/payouts", h.franchisePayoutWorkspace)
			mux.HandleFunc("GET /admin/api/v1/settlements/payouts", h.settlementPayouts)
			mux.HandleFunc("GET /admin/api/v1/settlements/payouts/{payout_id}", h.settlementPayout)
			mux.HandleFunc("GET /admin/api/v1/settlements/supplier-policies", h.supplierPolicyWorkspace)
			if r := serve(mux, http.MethodGet, path, nil, "", "", ""); r.Code != http.StatusUnauthorized {
				t.Fatal(r.Code)
			}
			p := testPrincipal(RoleSuperAdmin)
			p.AuthMethods = []string{"password"}
			if r := serve(mux, http.MethodGet, path, nil, issue(t, store, p), "", ""); r.Code != http.StatusForbidden {
				t.Fatal(r.Code)
			}
			if r := serve(mux, http.MethodGet, path, nil, issue(t, store, testPrincipal(RoleSupportAdmin)), "", ""); r.Code != http.StatusForbidden {
				t.Fatal(r.Code)
			}
			if spy.calls != 0 {
				t.Fatal("unauthorized request reached source")
			}
			token := issue(t, store, testPrincipal(RoleSuperAdmin))
			response := serve(mux, http.MethodGet, path+"?country=NG&tenant_id=other&limit=17&cursor=member-prev", nil, token, "", "")
			if response.Code != http.StatusOK || spy.calls != 1 || spy.tenant != "tenant-1" || spy.country != "IN" {
				t.Fatalf("unscoped source: %d %#v", response.Code, spy)
			}
			if (path == "/admin/api/v1/participants" || path == "/admin/api/v1/settlements/payouts") && (spy.limit != 17 || spy.cursor != "member-prev") {
				t.Fatal("pagination filters were lost")
			}
			spy.err = errors.New("private database failure")
			response = serve(mux, http.MethodGet, path, nil, token, "", "")
			if response.Code != http.StatusServiceUnavailable || strings.Contains(response.Body.String(), "private database") {
				t.Fatalf("unmasked authority error: %d %s", response.Code, response.Body.String())
			}
		})
	}
}

func TestParticipantReadRejectsInvalidPaginationBeforeQuery(t *testing.T) {
	store, _ := NewMemorySessionStore(func() time.Time { return testNow })
	spy := &operationalReadSpy{}
	h := &Handler{sessions: store, clock: func() time.Time { return testNow }, participants: participantReadSpy{spy}}
	token := issue(t, store, testPrincipal(RoleSuperAdmin))
	for _, limit := range []string{"0", "501", "invalid"} {
		r := serve(http.HandlerFunc(h.participantsWorkspace), http.MethodGet, "/admin/api/v1/participants?limit="+limit, nil, token, "", "")
		if r.Code != http.StatusUnprocessableEntity {
			t.Fatal(r.Code)
		}
	}
	if spy.calls != 0 {
		t.Fatal("invalid pagination reached source")
	}
}
