package advertising

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
)

// The transaction listener is private to the verified gateway. Scope fields are
// injected there after JWT verification, never decoded from mobile payloads.
type PublicApplication interface {
	Placement(context.Context, Scope, string, string) (Placement, error)
	RecordDiagnostic(context.Context, Scope, DiagnosticInput) (DiagnosticReceipt, error)
}
type HandlerOptions struct {
	TenantID  string
	Countries []string
}
type Handler struct {
	service   PublicApplication
	tenant    string
	countries map[string]bool
}

func NewHandler(service PublicApplication, o HandlerOptions) (http.Handler, error) {
	if service == nil || !validUUID(o.TenantID) || len(o.Countries) == 0 || len(o.Countries) > 32 {
		return nil, ErrInvalid
	}
	h := &Handler{service: service, tenant: o.TenantID, countries: map[string]bool{}}
	for _, c := range o.Countries {
		if !countryPattern.MatchString(c) || h.countries[c] {
			return nil, ErrInvalid
		}
		h.countries[c] = true
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/advertising/placements/{placement}", h.placement)
	mux.HandleFunc("POST /v1/advertising/diagnostics", h.diagnostic)
	return mux, nil
}
func (h *Handler) scope(w http.ResponseWriter, r *http.Request) (Scope, bool) {
	scope := Scope{TenantID: r.Header.Get("X-Planext4u-Tenant"), Country: r.Header.Get("X-Planext4u-Country"), ApplicationScope: "CUSTOMER", SubjectID: r.Header.Get("X-Planext4u-Subject"), SessionID: r.Header.Get("X-Planext4u-Session")}
	customer, guest := false, false
	for _, role := range strings.Split(r.Header.Get("X-Planext4u-Roles"), ",") {
		switch strings.TrimSpace(role) {
		case "CUSTOMER":
			customer = true
		case "GUEST":
			guest = true
		}
	}
	if !customer || guest || scope.TenantID != h.tenant || !h.countries[scope.Country] || !scopeValid(scope, true) || !validUUID(scope.SessionID) {
		writeAdvertisingProblem(w, r, ErrForbidden)
		return Scope{}, false
	}
	return scope, true
}
func (h *Handler) placement(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	scope, ok := h.scope(w, r)
	if !ok {
		return
	}
	query := r.URL.Query()
	if len(query) != 1 || len(query["platform"]) != 1 {
		writeAdvertisingProblem(w, r, ErrInvalid)
		return
	}
	value, e := h.service.Placement(r.Context(), scope, query.Get("platform"), r.PathValue("placement"))
	if e != nil {
		writeAdvertisingProblem(w, r, e)
		return
	}
	writeAdvertisingJSON(w, 200, value)
}
func (h *Handler) diagnostic(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	scope, ok := h.scope(w, r)
	if !ok {
		return
	}
	if r.URL.RawQuery != "" {
		writeAdvertisingProblem(w, r, ErrInvalid)
		return
	}
	defer r.Body.Close()
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
	decoder.DisallowUnknownFields()
	var input DiagnosticInput
	if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF {
		writeAdvertisingProblem(w, r, ErrInvalid)
		return
	}
	value, e := h.service.RecordDiagnostic(r.Context(), scope, input)
	if e != nil {
		writeAdvertisingProblem(w, r, e)
		return
	}
	writeAdvertisingJSON(w, 200, value)
}
func writeAdvertisingJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
func writeAdvertisingProblem(w http.ResponseWriter, r *http.Request, e error) {
	status, code, message, retry := 500, "ADVERTISING_UNAVAILABLE", "Advertising is temporarily unavailable.", true
	switch {
	case errors.Is(e, ErrPending):
		status, code, message = 503, "ADVERTISING_IMPORT_PENDING", "The report import is still being checked."
		w.Header().Set("Retry-After", "2")
	case errors.Is(e, ErrProviderUnavailable), errors.Is(e, ErrUnavailable):
		status = 503
	case errors.Is(e, ErrRateLimited):
		status, code, message = 429, "ADVERTISING_RATE_LIMITED", "Please wait before trying again."
		w.Header().Set("Retry-After", "60")
	case errors.Is(e, ErrForbidden):
		status, code, message, retry = 403, "ADVERTISING_SCOPE_REQUIRED", "An active customer session is required.", false
	case errors.Is(e, ErrConflict):
		status, code, message, retry = 409, "ADVERTISING_CONTEXT_CHANGED", "Advertising settings changed. Refresh and try again.", false
	case errors.Is(e, ErrNotFound):
		status, code, message, retry = 404, "ADVERTISING_NOT_FOUND", "Advertising settings were not found.", false
	case errors.Is(e, ErrInvalid):
		status, code, message, retry = 422, "ADVERTISING_REQUEST_INVALID", "The advertising request is invalid.", false
	}
	writeAdvertisingJSON(w, status, map[string]any{"error": map[string]any{"code": code, "message": message, "correlation_id": r.Header.Get("X-Correlation-ID"), "retryable": retry, "field_errors": []any{}, "details": map[string]any{}}})
}
