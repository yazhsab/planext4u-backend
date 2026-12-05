package supply

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDisabledVendorBankReplacementUsesSupplyErrorEnvelope(t *testing.T) {
	t.Parallel()
	const path = "/v1/vendor/bank-replacement-requests"
	handler := NewVendorBankReplacementHandler(nil)
	for _, tc := range []struct {
		name, method, path, country, role string
		status                            int
		code                              string
	}{
		{"current", http.MethodGet, path + "/current", "IN", "VENDOR", http.StatusNotFound, "VENDOR_BANK_REPLACEMENT_DISABLED"},
		{"submit", http.MethodPost, path, "IN", "VENDOR", http.StatusNotFound, "VENDOR_BANK_REPLACEMENT_DISABLED"},
		{"cancel", http.MethodPost, path + "/f540ff81-2441-4c90-88d9-89884d80d3e1/cancel", "IN", "VENDOR", http.StatusNotFound, "VENDOR_BANK_REPLACEMENT_DISABLED"},
		{"role", http.MethodGet, path + "/current", "IN", "RIDER", http.StatusForbidden, "VENDOR_BANK_REPLACEMENT_FORBIDDEN"},
		{"country", http.MethodGet, path + "/current", "NG", "VENDOR", http.StatusForbidden, "VENDOR_BANK_REPLACEMENT_FORBIDDEN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := httptest.NewRequest(tc.method, tc.path, nil)
			request.Header.Set("X-Planext4u-Tenant", "34582d02-1eb7-420c-aa87-22ebd68784e0")
			request.Header.Set("X-Planext4u-Subject", "2c2f372c-54c3-4928-8476-49a4609d38de")
			request.Header.Set("X-Planext4u-Country", tc.country)
			request.Header.Set("X-Planext4u-Roles", tc.role)
			request.Header.Set("X-Correlation-ID", "corr-bank-replacement-disabled")
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)

			var body struct {
				Error struct {
					Code          string `json:"code"`
					Message       string `json:"message"`
					CorrelationID string `json:"correlation_id"`
					Retryable     bool   `json:"retryable"`
				} `json:"error"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
				t.Fatalf("problem body was not JSON: %v", err)
			}
			if response.Code != tc.status || body.Error.Code != tc.code || body.Error.Message == "" ||
				body.Error.CorrelationID != "corr-bank-replacement-disabled" || body.Error.Retryable ||
				response.Header().Get("Cache-Control") != "no-store" ||
				!strings.HasPrefix(response.Header().Get("Content-Type"), "application/json") {
				t.Fatalf("unexpected problem response: status=%d body=%#v headers=%v", response.Code, body, response.Header())
			}
		})
	}
}
