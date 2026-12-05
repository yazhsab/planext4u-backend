package qcommercedispatch

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
)

type Handler struct{ service *Service }

func NewCustomerHandler(service *Service) (http.Handler, error) {
	if service == nil {
		return nil, ErrInvalid
	}
	h := &Handler{service}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/orders/{order_id}/delivery-codes", h.codes)
	mux.HandleFunc("POST /v1/orders/{order_id}/delivery-codes/{task_id}/reissue", h.reissue)
	return mux, nil
}
func customerActor(r *http.Request) (CustomerScope, bool) {
	allowed := false
	for _, role := range strings.FieldsFunc(r.Header.Get("X-Planext4u-Roles"), func(v rune) bool { return v == ',' || v == ' ' }) {
		if role == "CUSTOMER" {
			allowed = true
		}
	}
	scope := CustomerScope{TenantID: r.Header.Get("X-Planext4u-Tenant"), Country: r.Header.Get("X-Planext4u-Country"), CustomerID: r.Header.Get("X-Planext4u-Subject")}
	return scope, allowed && customerScopeValid(scope)
}
func (h *Handler) codes(w http.ResponseWriter, r *http.Request) {
	s, ok := customerActor(r)
	if !ok {
		problem(w, r, ErrForbidden)
		return
	}
	values, e := h.service.CustomerCodes(r.Context(), s, r.PathValue("order_id"))
	if e != nil {
		problem(w, r, e)
		return
	}
	write(w, 200, map[string]any{"items": values})
}
func (h *Handler) reissue(w http.ResponseWriter, r *http.Request) {
	s, ok := customerActor(r)
	if !ok {
		problem(w, r, ErrForbidden)
		return
	}
	if !id(r.PathValue("order_id")) || !id(r.PathValue("task_id")) {
		problem(w, r, ErrInvalid)
		return
	}
	o, e := loadTaskOTP(r.Context(), h.service.pool, s, r.PathValue("task_id"))
	if e != nil || o.Order != r.PathValue("order_id") {
		if e == nil {
			e = ErrNotFound
		}
		problem(w, r, e)
		return
	}
	defer r.Body.Close()
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	d.DisallowUnknownFields()
	var input struct {
		ExpectedRevision int64 `json:"expected_revision"`
	}
	if d.Decode(&input) != nil || d.Decode(new(any)) != io.EOF {
		problem(w, r, ErrInvalid)
		return
	}
	value, replayed, e := h.service.ReissueOTP(r.Context(), s, r.PathValue("task_id"), r.Header.Get("Idempotency-Key"), input.ExpectedRevision)
	if e != nil {
		problem(w, r, e)
		return
	}
	if replayed {
		w.Header().Set("Idempotency-Replayed", "true")
	}
	write(w, 200, value)
}
func write(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
func problem(w http.ResponseWriter, r *http.Request, e error) {
	status, code, message := 503, "DELIVERY_CODE_UNAVAILABLE", "The delivery code is temporarily unavailable. Try again later."
	switch {
	case errors.Is(e, ErrForbidden):
		status, code, message = 403, "DELIVERY_CODE_FORBIDDEN", "Customer access is required."
	case errors.Is(e, ErrNotFound):
		status, code, message = 404, "DELIVERY_CODE_NOT_FOUND", "This active delivery was not found."
	case errors.Is(e, ErrInvalid):
		status, code, message = 422, "DELIVERY_CODE_INVALID", "Check the delivery code request."
	case errors.Is(e, ErrConflict):
		status, code, message = 409, "DELIVERY_CODE_CHANGED", "Refresh the delivery before requesting a new code."
	case errors.Is(e, ErrCodeExpired):
		status, code, message = 409, "DELIVERY_CODE_EXPIRED", "Request a new delivery code before confirming handover."
	}
	write(w, status, map[string]any{"error": map[string]any{"code": code, "message": message, "correlation_id": r.Header.Get("X-Correlation-ID"), "retryable": status >= 500, "field_errors": []any{}, "details": map[string]any{}}})
}
