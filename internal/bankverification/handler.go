package bankverification

import (
	"encoding/json"
	"errors"
	"github.com/google/uuid"
	"io"
	"net/http"
	"strings"
)

type Handler struct{ service *Service }

func NewHandler(service *Service) (http.Handler, error) {
	if service == nil {
		return nil, ErrInvalid
	}
	handler := &Handler{service: service}
	mux := http.NewServeMux()
	for _, role := range []string{"vendor", "rider", "franchise"} {
		prefix := "/v1/" + role + "/bank-verifications"
		mux.HandleFunc("POST "+prefix, handler.start)
		mux.HandleFunc("GET "+prefix+"/current", handler.current)
		mux.HandleFunc("POST "+prefix+"/{session_id}/refresh", handler.refresh)
	}
	mux.HandleFunc("GET /v1/franchise/eligibility", handler.franchiseEligibility)
	return mux, nil
}
func (handler *Handler) franchiseEligibility(writer http.ResponseWriter, request *http.Request) {
	scope, err := handler.scope(request, true)
	if err != nil {
		problem(writer, request, err)
		return
	}
	eligible := false
	if scope.Country != "IN" {
		write(writer, http.StatusOK, map[string]bool{"eligible": false, "bank_verification_available": false})
		return
	}
	if handler.service.franchiseEligibility != nil {
		eligible, err = handler.service.franchiseEligibility.EligibleFranchiseHolder(request.Context(), scope)
		if err != nil {
			problem(writer, request, ErrUnavailable)
			return
		}
	}
	write(writer, http.StatusOK, map[string]bool{"eligible": eligible, "bank_verification_available": eligible && handler.service.provider != nil})
}
func (handler *Handler) scope(request *http.Request, unsupportedCountry ...bool) (Scope, error) {
	role := "VENDOR"
	if strings.HasPrefix(request.URL.Path, "/v1/rider/") {
		role = "RIDER"
	} else if strings.HasPrefix(request.URL.Path, "/v1/franchise/") {
		role = "FRANCHISE"
	}
	scope := Scope{TenantID: request.Header.Get("X-Planext4u-Tenant"), Country: request.Header.Get("X-Planext4u-Country"), Subject: request.Header.Get("X-Planext4u-Subject"), Role: role}
	allowed := false
	for _, granted := range strings.FieldsFunc(request.Header.Get("X-Planext4u-Roles"), func(r rune) bool { return r == ',' || r == ' ' }) {
		if granted == role || role == "FRANCHISE" && (granted == "CUSTOMER" || granted == "VENDOR" || granted == "RIDER") {
			allowed = true
		}
	}
	if !allowed {
		return Scope{}, ErrForbidden
	}
	allowUnsupported := len(unsupportedCountry) > 0 && unsupportedCountry[0] && scope.Role == "FRANCHISE" && uuid.Validate(scope.TenantID) == nil && uuid.Validate(scope.Subject) == nil && scope.Country == "NG"
	if !validScope(scope) && !allowUnsupported {
		return Scope{}, ErrInvalid
	}
	return scope, nil
}
func (handler *Handler) start(writer http.ResponseWriter, request *http.Request) {
	scope, err := handler.scope(request)
	if err != nil {
		problem(writer, request, err)
		return
	}
	defer request.Body.Close()
	var input struct {
		HolderName string `json:"holder_name"`
	}
	decoder := json.NewDecoder(io.LimitReader(request.Body, 4096))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		problem(writer, request, ErrInvalid)
		return
	}
	value, err := handler.service.Start(request.Context(), scope, request.Header.Get("Idempotency-Key"), input.HolderName)
	if err != nil {
		problem(writer, request, err)
		return
	}
	write(writer, http.StatusCreated, value)
}
func (handler *Handler) current(writer http.ResponseWriter, request *http.Request) {
	scope, err := handler.scope(request)
	if err != nil {
		problem(writer, request, err)
		return
	}
	value, err := handler.service.Current(request.Context(), scope)
	if err != nil {
		problem(writer, request, err)
		return
	}
	write(writer, http.StatusOK, value)
}
func (handler *Handler) refresh(writer http.ResponseWriter, request *http.Request) {
	scope, err := handler.scope(request)
	if err != nil {
		problem(writer, request, err)
		return
	}
	defer request.Body.Close()
	var input struct{}
	decoder := json.NewDecoder(io.LimitReader(request.Body, 1024))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		problem(writer, request, ErrInvalid)
		return
	}
	value, err := handler.service.Refresh(request.Context(), scope, request.PathValue("session_id"))
	if err != nil {
		problem(writer, request, err)
		return
	}
	write(writer, http.StatusOK, value)
}
func write(writer http.ResponseWriter, status int, value any) {
	writer.Header().Set("Content-Type", "application/json")
	writer.Header().Set("Cache-Control", "no-store")
	writer.WriteHeader(status)
	_ = json.NewEncoder(writer).Encode(value)
}
func problem(writer http.ResponseWriter, request *http.Request, err error) {
	status, code, message := http.StatusInternalServerError, "BANK_VERIFICATION_FAILED", "Bank verification could not be completed."
	switch {
	case errors.Is(err, ErrForbidden):
		status, code, message = 403, "BANK_VERIFICATION_FORBIDDEN", "This onboarding verification is not available to your role."
	case errors.Is(err, ErrInvalid):
		status, code, message = 422, "BANK_VERIFICATION_INVALID", "Check the onboarding name and request."
	case errors.Is(err, ErrNotFound):
		status, code, message = 404, "BANK_VERIFICATION_NOT_FOUND", "Bank verification was not found."
	case errors.Is(err, ErrConflict):
		status, code, message = 409, "BANK_VERIFICATION_CONFLICT", "Verification changed. Refresh and retry."
	case errors.Is(err, ErrUnavailable):
		status, code, message = 503, "BANK_VERIFICATION_UNAVAILABLE", "Bank verification is temporarily unavailable. Retry later."
	case errors.Is(err, ErrUnverified):
		status, code, message = 422, "BANK_ACCOUNT_NOT_VERIFIED", "A provider-verified bank account matching the onboarding name is required."
	}
	correlation := request.Header.Get("X-Correlation-ID")
	if correlation == "" {
		correlation = "unavailable"
	}
	write(writer, status, map[string]any{"error": map[string]any{"code": code, "message": message, "correlation_id": correlation, "retryable": status >= 500, "field_errors": []any{}, "details": map[string]any{}}})
}
