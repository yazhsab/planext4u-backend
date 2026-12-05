package adminshell

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/franchise"
)

type franchiseReaderSpy struct {
	tenant, country string
	calls           int
	err             error
}

func (s *franchiseReaderSpy) Workspace(_ context.Context, tenant, country string) (franchise.Workspace, error) {
	s.tenant, s.country = tenant, country
	s.calls++
	return franchise.Workspace{Centers: []franchise.Center{}, Licenses: []franchise.License{}, Costs: []franchise.CostRecord{}, Statements: []franchise.Statement{}, Entries: []franchise.Entry{}, PolicyVersion: "prd-finance-v1"}, s.err
}

func TestFranchiseReadUsesMFACapabilityAndServerCountry(t *testing.T) {
	store, _ := NewMemorySessionStore(func() time.Time { return testNow })
	reader := &franchiseReaderSpy{}
	h := &Handler{sessions: store, clock: func() time.Time { return testNow }, requireMFA: true, franchiseService: reader}
	endpoint := http.HandlerFunc(h.franchiseWorkspace)
	if response := serve(endpoint, http.MethodGet, "/admin/api/v1/franchise", nil, "", "", ""); response.Code != http.StatusUnauthorized {
		t.Fatal(response.Code)
	}
	principal := testPrincipal(RoleSuperAdmin)
	principal.AuthMethods = []string{"password"}
	if response := serve(endpoint, http.MethodGet, "/admin/api/v1/franchise", nil, issue(t, store, principal), "", ""); response.Code != http.StatusForbidden {
		t.Fatal(response.Code)
	}
	if response := serve(endpoint, http.MethodGet, "/admin/api/v1/franchise", nil, issue(t, store, testPrincipal(RoleAuditor)), "", ""); response.Code != http.StatusForbidden {
		t.Fatal(response.Code)
	}
	if reader.calls != 0 {
		t.Fatal("unauthorized read reached franchise authority")
	}
	token := issue(t, store, testPrincipal(RoleSuperAdmin))
	response := serve(endpoint, http.MethodGet, "/admin/api/v1/franchise?country=NG&tenant_id=other", nil, token, "", "")
	if response.Code != http.StatusOK || reader.tenant != "tenant-1" || reader.country != "IN" {
		t.Fatalf("unscoped response: %d %s %s", response.Code, reader.tenant, reader.country)
	}
	reader.err = errors.New("private database failure")
	response = serve(endpoint, http.MethodGet, "/admin/api/v1/franchise", nil, token, "", "")
	assertStatusAndCode(t, response, http.StatusServiceUnavailable, "FRANCHISE_UNAVAILABLE")
}
