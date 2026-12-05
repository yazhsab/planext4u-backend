package social

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestOwnerProfileRequestRequiresExplicitPrivacyAndRejectsAuthorityOverrides(t *testing.T) {
	service := testService(t)
	handler, _ := NewHandler(service)
	for _, body := range []string{`{"display_name":"Owner","bio":"bio"}`, `{"display_name":"Owner","bio":"bio","private":false,"verified":true}`, `{"display_name":"Owner","bio":"bio","private":false,"follower_count":100}`, `{"display_name":"Owner","bio":"bio","private":false,"roles":["ADMIN"]}`} {
		request := httptest.NewRequest(http.MethodPost, "/v1/social/me/profile", strings.NewReader(body))
		request.Header.Set("X-Planext4u-Tenant", "tenant-synthetic-001")
		request.Header.Set("X-Planext4u-Country", "IN")
		request.Header.Set("X-Planext4u-Subject", "customer-synthetic-001")
		request.Header.Set("X-Planext4u-Roles", "CUSTOMER")
		request.Header.Set("If-Match", `"1"`)
		request.Header.Set("Idempotency-Key", "profile-authority-guard-001")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusUnprocessableEntity {
			t.Fatalf("authority override accepted: %d %s", response.Code, response.Body)
		}
	}
}
