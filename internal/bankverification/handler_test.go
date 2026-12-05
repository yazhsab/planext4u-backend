package bankverification

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHandlerRejectsRawBankDetailsAndCrossOwnerRequests(t *testing.T) {
	service, _, _, _ := bankFixture(t)
	handler, _ := NewHandler(service)
	scope := bankScope()
	send := func(method, path, body, subject, roles string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, path, strings.NewReader(body))
		request.Header.Set("X-Planext4u-Tenant", scope.TenantID)
		request.Header.Set("X-Planext4u-Country", scope.Country)
		request.Header.Set("X-Planext4u-Subject", subject)
		request.Header.Set("X-Planext4u-Roles", roles)
		request.Header.Set("Idempotency-Key", "handler-bank-key-001")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	response := send("POST", "/v1/vendor/bank-verifications", `{"holder_name":"Local Vendor","account_number":"1234567890"}`, scope.Subject, "VENDOR")
	if response.Code != 422 || strings.Contains(response.Body.String(), "1234567890") {
		t.Fatalf("raw account response: %d %s", response.Code, response.Body.String())
	}
	response = send("POST", "/v1/vendor/bank-verifications", `{"holder_name":"Local Vendor"}`, scope.Subject, "RIDER")
	if response.Code != http.StatusForbidden {
		t.Fatalf("wrong role: %d", response.Code)
	}
	response = send("POST", "/v1/vendor/bank-verifications", `{"holder_name":"Local Vendor"}`, scope.Subject, "VENDOR")
	if response.Code != 201 || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("start: %d %s", response.Code, response.Body.String())
	}
	current, _ := service.repository.Current(t.Context(), scope)
	response = send("POST", "/v1/vendor/bank-verifications/"+current.ID+"/refresh", `{}`, "33333333-3333-4333-8333-333333333333", "VENDOR")
	if response.Code != 404 {
		t.Fatalf("cross-owner refresh: %d", response.Code)
	}
	response = send("POST", "/v1/rider/bank-verifications/"+current.ID+"/refresh", `{}`, scope.Subject, "VENDOR RIDER")
	if response.Code != 404 {
		t.Fatalf("cross-role refresh: %d", response.Code)
	}
}
