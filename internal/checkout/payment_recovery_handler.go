package checkout

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"

	"github.com/yazhsab/planext4u-backend/internal/payment"
)

func (h *Handler) listPaymentRecovery(w http.ResponseWriter, r *http.Request) {
	scope, ok := customerScope(w, r)
	if !ok {
		return
	}
	if r.ContentLength != 0 || len(r.URL.RawQuery) > 4096 {
		writeProblem(w, r, 422, "PAYMENT_RECOVERY_REQUEST_INVALID", "The payment recovery request is invalid.")
		return
	}
	input := payment.RecoveryRequest{}
	query, queryErr := url.ParseQuery(r.URL.RawQuery)
	if queryErr != nil {
		writeProblem(w, r, 422, "PAYMENT_RECOVERY_REQUEST_INVALID", "The payment recovery request is invalid.")
		return
	}
	for name, values := range query {
		if len(values) != 1 || values[0] == "" {
			writeProblem(w, r, 422, "PAYMENT_RECOVERY_REQUEST_INVALID", "The payment recovery request is invalid.")
			return
		}
		switch name {
		case "cursor":
			input.Cursor = values[0]
		case "limit":
			limit, e := strconv.Atoi(values[0])
			if e != nil || limit < 1 || limit > 50 {
				writeProblem(w, r, 422, "PAYMENT_RECOVERY_REQUEST_INVALID", "The payment recovery request is invalid.")
				return
			}
			input.Limit = limit
		default:
			writeProblem(w, r, 422, "PAYMENT_RECOVERY_REQUEST_INVALID", "The payment recovery request is invalid.")
			return
		}
	}
	source, ok := h.service.deps.Payment.(payment.RecoveryReader)
	if !ok {
		writePaymentRecoveryUnavailable(w, r)
		return
	}
	page, e := source.ListRecovery(r.Context(), payment.Scope{TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID}, input)
	if errors.Is(e, payment.ErrInvalidRequest) {
		writeProblem(w, r, 422, "PAYMENT_RECOVERY_REQUEST_INVALID", "The payment recovery request is invalid.")
		return
	}
	if e != nil {
		writePaymentRecoveryUnavailable(w, r)
		return
	}
	writeJSON(w, 200, page, false)
}

func writePaymentRecoveryUnavailable(w http.ResponseWriter, r *http.Request) {
	correlation := r.Header.Get("X-Correlation-ID")
	if correlation == "" {
		correlation = "unavailable"
	}
	w.Header().Set("Retry-After", "5")
	writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": map[string]any{"code": "PAYMENT_RECOVERY_UNAVAILABLE", "message": "Your pending payments could not be checked. Try again later.", "correlation_id": correlation, "retryable": true, "field_errors": []any{}, "details": map[string]any{}}}, false)
}
