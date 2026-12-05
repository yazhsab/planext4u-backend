package bookingbalance

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
)

type Application interface {
	Get(context.Context, Scope, string) (View, error)
	Collect(context.Context, Scope, string, string, Request) (View, bool, error)
}
type handler struct{ service Application }

func NewHandler(service Application) (http.Handler, error) {
	if service == nil {
		return nil, ErrInvalid
	}
	h := &handler{service}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/service-bookings/{booking_id}/balance", h.get)
	mux.HandleFunc("POST /v1/service-bookings/{booking_id}/balance", h.collect)
	return mux, nil
}
func requestScope(w http.ResponseWriter, r *http.Request) (Scope, bool) {
	v := Scope{TenantID: strings.TrimSpace(r.Header.Get("X-Planext4u-Tenant")), Country: strings.TrimSpace(r.Header.Get("X-Planext4u-Country")), CustomerID: strings.TrimSpace(r.Header.Get("X-Planext4u-Subject"))}
	allowed := false
	for _, role := range strings.Split(r.Header.Get("X-Planext4u-Roles"), ",") {
		if strings.TrimSpace(role) == "CUSTOMER" {
			allowed = true
		}
	}
	if !validScope(v) || !allowed {
		problem(w, r, http.StatusForbidden, "BOOKING_BALANCE_SCOPE_REQUIRED", "An authenticated customer account is required.")
		return Scope{}, false
	}
	return v, true
}
func (h *handler) get(w http.ResponseWriter, r *http.Request) {
	scope, ok := requestScope(w, r)
	if !ok {
		return
	}
	v, err := h.service.Get(r.Context(), scope, r.PathValue("booking_id"))
	if err != nil {
		respondError(w, r, err)
		return
	}
	write(w, http.StatusOK, v)
}
func (h *handler) collect(w http.ResponseWriter, r *http.Request) {
	scope, ok := requestScope(w, r)
	if !ok {
		return
	}
	var input Request
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF {
		respondError(w, r, ErrInvalid)
		return
	}
	v, replay, err := h.service.Collect(r.Context(), scope, r.Header.Get("Idempotency-Key"), r.PathValue("booking_id"), input)
	if replay {
		w.Header().Set("Idempotency-Replayed", "true")
	}
	if errors.Is(err, ErrPending) && v.IntentID != "" {
		write(w, http.StatusAccepted, v)
		return
	}
	if err != nil {
		respondError(w, r, err)
		return
	}
	status := http.StatusCreated
	if replay {
		status = http.StatusOK
	}
	write(w, status, v)
}
func respondError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, ErrInvalid):
		problem(w, r, http.StatusUnprocessableEntity, "BOOKING_BALANCE_INVALID", "The balance request is invalid.")
	case errors.Is(err, ErrNotFound):
		problem(w, r, http.StatusNotFound, "BOOKING_BALANCE_NOT_FOUND", "The booking was not found.")
	case errors.Is(err, ErrConflict):
		problem(w, r, http.StatusConflict, "BOOKING_BALANCE_CHANGED", "Refresh the booking before paying its remaining balance.")
	case errors.Is(err, ErrIncomplete):
		problem(w, r, http.StatusConflict, "BOOKING_BALANCE_REVIEW_REQUIRED", "The original booking payment requires review.")
	default:
		problem(w, r, http.StatusServiceUnavailable, "BOOKING_BALANCE_UNAVAILABLE", "The booking balance is temporarily unavailable.")
	}
}
func problem(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	correlation := r.Header.Get("X-Correlation-ID")
	if correlation == "" {
		correlation = "corr-unavailable"
	}
	write(w, status, map[string]any{"error": map[string]any{"code": code, "message": message, "correlation_id": correlation, "retryable": status >= 500, "field_errors": []any{}, "details": map[string]any{}}})
}
func write(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
