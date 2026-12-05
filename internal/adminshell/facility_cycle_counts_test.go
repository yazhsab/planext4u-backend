package adminshell

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/qcommerce"
)

type countReadSpy struct {
	tenant, country, facility string
	cursor                    int64
	limit, calls              int
	err                       error
}

func (s *countReadSpy) CycleCounts(_ context.Context, tenant, country, facility string, cursor int64, limit int) (qcommerce.CycleCountPage, error) {
	s.tenant = tenant
	s.country = country
	s.facility = facility
	s.cursor = cursor
	s.limit = limit
	s.calls++
	return qcommerce.CycleCountPage{Items: []qcommerce.CycleCountReceipt{}}, s.err
}
func TestFacilityCountReadIsSessionScopedBoundedAndMFAProtected(t *testing.T) {
	store, _ := NewMemorySessionStore(func() time.Time { return testNow })
	h := &Handler{sessions: store, clock: func() time.Time { return testNow }, requireMFA: true}
	reader := &countReadSpy{}
	mux := http.NewServeMux()
	RegisterFacilityCycleCountRoutes(mux, h, reader)
	path := "/admin/api/v1/organization/facilities/10000000-0000-4000-8000-000000000001/cycle-counts"
	if r := serve(mux, "GET", path, nil, "", "", ""); r.Code != 401 {
		t.Fatal(r.Code)
	}
	p := testPrincipal(RoleSuperAdmin)
	p.AuthMethods = []string{"password"}
	if r := serve(mux, "GET", path, nil, issue(t, store, p), "", ""); r.Code != 403 {
		t.Fatal(r.Code)
	}
	if r := serve(mux, "GET", path, nil, issue(t, store, testPrincipal(RoleSupportAdmin)), "", ""); r.Code != 403 {
		t.Fatal(r.Code)
	}
	if reader.calls != 0 {
		t.Fatal("unauthorized read reached source")
	}
	token := issue(t, store, testPrincipal(RoleSuperAdmin))
	for _, q := range []string{"limit=0", "limit=101", "limit=invalid", "cursor=-1", "cursor=invalid", "cursor=9223372036854775808"} {
		if r := serve(mux, "GET", path+"?"+q, nil, token, "", ""); r.Code != 422 {
			t.Fatal("invalid filters", q, r.Code)
		}
	}
	if reader.calls != 0 {
		t.Fatal("invalid filters reached source")
	}
	r := serve(mux, "GET", path+"?tenant_id=other&country=NG&cursor=19&limit=17", nil, token, "", "")
	if r.Code != 200 || reader.calls != 1 || reader.tenant != "tenant-1" || reader.country != "IN" || reader.cursor != 19 || reader.limit != 17 {
		t.Fatal("source scope/filter lost", r.Code, reader)
	}
	reader.err = errors.New("private database credentials")
	r = serve(mux, "GET", path, nil, token, "", "")
	if r.Code != 503 || strings.Contains(r.Body.String(), "credentials") {
		t.Fatal("unmasked count read error", r.Code, r.Body.String())
	}
	reader.err = qcommerce.ErrInvalid
	r = serve(mux, "GET", path, nil, token, "", "")
	if r.Code != 422 {
		t.Fatal(r.Code)
	}
}
