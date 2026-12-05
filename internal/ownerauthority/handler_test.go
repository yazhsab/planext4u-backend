package ownerauthority

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestOwnerVerificationHTTPRejectsBooleanOverridesAndScopeSubstitution(t *testing.T) {
	service, _, _, _, scope := ownerFixture(t)
	handler, _ := NewHandler(service)
	invoke := func(method, path, body, role string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, path, strings.NewReader(body))
		request.Header.Set("X-Planext4u-Tenant", scope.TenantID)
		request.Header.Set("X-Planext4u-Country", scope.Country)
		request.Header.Set("X-Planext4u-Subject", scope.Subject)
		request.Header.Set("X-Planext4u-Roles", role)
		request.Header.Set("Idempotency-Key", "owner-http-stable-key01")
		writer := httptest.NewRecorder()
		handler.ServeHTTP(writer, request)
		return writer
	}
	if value := invoke(http.MethodPost, "/v1/homes/owner-verifications", `{"legal_name":"Asha Example"}`, "VENDOR"); value.Code != 403 {
		t.Fatalf("wrong role: %d", value.Code)
	}
	for _, body := range []string{`{"legal_name":"Asha Example","verified":true}`, `{"legal_name":"Asha Example","subject_id":"other"}`, `{"legal_name":"Asha Example"}` + strings.Repeat(" ", 4096)} {
		if value := invoke(http.MethodPost, "/v1/homes/owner-verifications", body, "CUSTOMER"); value.Code != 422 {
			t.Fatalf("client attestation/body overflow: %d %s", value.Code, value.Body.String())
		}
	}
	value := invoke(http.MethodPost, "/v1/homes/owner-verifications", `{"legal_name":"Asha Example"}`, "CUSTOMER")
	if value.Code != 201 || value.Header().Get("Cache-Control") != "no-store" || strings.Contains(value.Body.String(), "Asha") {
		t.Fatalf("hosted response: %d %s", value.Code, value.Body.String())
	}
	if value := invoke(http.MethodGet, "/v1/homes/owner-verifications/current", "", "CUSTOMER"); value.Code != 200 {
		t.Fatalf("current route: %d %s", value.Code, value.Body.String())
	}
}
