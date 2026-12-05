package walletcash

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
)

type Application interface {
	Account(context.Context, Scope) (Account, error)
	GetTopup(context.Context, Scope, string) (Topup, error)
	ListTopups(context.Context, Scope) ([]Topup, error)
	CreateTopup(context.Context, Scope, string, TopupRequest) (Topup, bool, error)
}
type handler struct{ service Application }

func NewHandler(service Application) (http.Handler, error) {
	if service == nil {
		return nil, ErrInvalid
	}
	h := &handler{service}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/wallet/cash", h.account)
	mux.HandleFunc("GET /v1/wallet/cash/topups", h.list)
	mux.HandleFunc("POST /v1/wallet/cash/topups", h.create)
	mux.HandleFunc("GET /v1/wallet/cash/topups/{topup_id}", h.get)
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
		problem(w, r, http.StatusForbidden, "CASH_WALLET_SCOPE_REQUIRED", "An authenticated customer account is required.")
		return Scope{}, false
	}
	return v, true
}
func (h *handler) account(w http.ResponseWriter, r *http.Request) {
	scope, ok := requestScope(w, r)
	if !ok {
		return
	}
	v, err := h.service.Account(r.Context(), scope)
	if err != nil {
		respondError(w, r, err)
		return
	}
	write(w, http.StatusOK, v)
}
func (h *handler) list(w http.ResponseWriter, r *http.Request) {
	scope, ok := requestScope(w, r)
	if !ok {
		return
	}
	v, err := h.service.ListTopups(r.Context(), scope)
	if err != nil {
		respondError(w, r, err)
		return
	}
	write(w, http.StatusOK, map[string]any{"topups": v})
}
func (h *handler) get(w http.ResponseWriter, r *http.Request) {
	scope, ok := requestScope(w, r)
	if !ok {
		return
	}
	v, err := h.service.GetTopup(r.Context(), scope, r.PathValue("topup_id"))
	if err != nil {
		respondError(w, r, err)
		return
	}
	write(w, http.StatusOK, v)
}
func (h *handler) create(w http.ResponseWriter, r *http.Request) {
	scope, ok := requestScope(w, r)
	if !ok {
		return
	}
	var input TopupRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF {
		respondError(w, r, ErrInvalid)
		return
	}
	v, replay, err := h.service.CreateTopup(r.Context(), scope, r.Header.Get("Idempotency-Key"), input)
	if replay {
		w.Header().Set("Idempotency-Replayed", "true")
	}
	if errors.Is(err, ErrPending) && v.ID != "" {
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
		problem(w, r, http.StatusUnprocessableEntity, "CASH_WALLET_INVALID", "The monetary wallet request is invalid.")
	case errors.Is(err, ErrNotFound):
		problem(w, r, http.StatusNotFound, "CASH_WALLET_NOT_FOUND", "The monetary wallet record was not found.")
	case errors.Is(err, ErrConflict):
		problem(w, r, http.StatusConflict, "CASH_WALLET_CHANGED", "This monetary wallet command has different authorized terms.")
	case errors.Is(err, ErrReview):
		problem(w, r, http.StatusConflict, "CASH_WALLET_REVIEW_REQUIRED", "The monetary wallet funding requires reconciliation.")
	default:
		problem(w, r, http.StatusServiceUnavailable, "CASH_WALLET_UNAVAILABLE", "The monetary wallet is temporarily unavailable.")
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
