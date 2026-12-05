package adminshell

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/franchise"
)

type retainedReaderSpy struct {
	tenant, country, source string
	calls                   int
	err                     error
}

func (s *retainedReaderSpy) RetainedReturnsEnabled() bool { return false }
func (s *retainedReaderSpy) RetainedReturnJobs(_ context.Context, tenant, country string) ([]franchise.RetainedReturnJob, error) {
	s.tenant, s.country = tenant, country
	s.calls++
	return []franchise.RetainedReturnJob{}, s.err
}
func (s *retainedReaderSpy) PreviewRetainedReturn(_ context.Context, tenant, country, id string) (franchise.RetainedReturnPreview, error) {
	s.tenant, s.country, s.source = tenant, country, id
	s.calls++
	return franchise.RetainedReturnPreview{SourceID: id, Currency: "INR", CostRevision: 1, ReturnCount: 1, ReturnFingerprint: strings.Repeat("a", 64)}, s.err
}

func TestRetainedReturnReadsRequireMFAAndUseOnlySessionScope(t *testing.T) {
	store, _ := NewMemorySessionStore(func() time.Time { return testNow })
	reader := &retainedReaderSpy{}
	h := &Handler{sessions: store, clock: func() time.Time { return testNow }, requireMFA: true, retainedReturns: reader}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /admin/api/v1/franchise/retained-returns", h.retainedReturnJobs)
	mux.HandleFunc("GET /admin/api/v1/franchise/retained-returns/{source_id}/preview", h.retainedReturnPreview)
	id := "10000000-0000-4000-8000-000000000001"
	paths := []string{"/admin/api/v1/franchise/retained-returns", "/admin/api/v1/franchise/retained-returns/" + id + "/preview"}
	for _, path := range paths {
		if r := serve(mux, http.MethodGet, path, nil, "", "", ""); r.Code != 401 {
			t.Fatal(r.Code)
		}
		p := testPrincipal(RoleSuperAdmin)
		p.AuthMethods = []string{"password"}
		if r := serve(mux, http.MethodGet, path, nil, issue(t, store, p), "", ""); r.Code != 403 {
			t.Fatal(r.Code)
		}
		if r := serve(mux, http.MethodGet, path, nil, issue(t, store, testPrincipal(RoleAuditor)), "", ""); r.Code != 403 {
			t.Fatal(r.Code)
		}
	}
	if reader.calls != 0 {
		t.Fatal("unauthorized financial read reached source authority")
	}
	token := issue(t, store, testPrincipal(RoleSuperAdmin))
	for _, path := range paths {
		r := serve(mux, http.MethodGet, path, nil, token, "", "")
		if r.Code != 200 || r.Header().Get("Cache-Control") != "no-store" || reader.tenant != "tenant-1" || reader.country != "IN" {
			t.Fatal(r.Code, r.Body.String(), reader)
		}
	}
	if reader.source != id {
		t.Fatal(reader.source)
	}
	for _, path := range []string{paths[0] + "?country=NG", paths[1] + "?tenant_id=other", "/admin/api/v1/franchise/retained-returns/not-an-id/preview"} {
		before := reader.calls
		r := serve(mux, http.MethodGet, path, nil, token, "", "")
		if r.Code != 422 || reader.calls != before {
			t.Fatal("untrusted scope or ID reached source reader", r.Code, reader.calls)
		}
	}
	reader.err = franchise.ErrIncomplete
	r := serve(mux, http.MethodGet, paths[1], nil, token, "", "")
	assertStatusAndCode(t, r, 409, "RETAINED_SOURCE_REVIEW_REQUIRED")
	reader.err = errors.New("private connection and receipt details")
	r = serve(mux, http.MethodGet, paths[0], nil, token, "", "")
	assertStatusAndCode(t, r, 503, "RETAINED_RETURNS_UNAVAILABLE")
	if strings.Contains(r.Body.String(), "private connection") {
		t.Fatal("dependency details leaked")
	}
}
