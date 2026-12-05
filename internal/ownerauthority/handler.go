package ownerauthority

import (
	"encoding/json"
	"errors"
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
	mux.HandleFunc("POST /v1/homes/owner-verifications", handler.start)
	mux.HandleFunc("GET /v1/homes/owner-verifications/current", handler.current)
	mux.HandleFunc("POST /v1/homes/owner-verifications/{session_id}/refresh", handler.refresh)
	return mux, nil
}
func ownerScope(request *http.Request) (Scope, error) {
	scope := Scope{TenantID: request.Header.Get("X-Planext4u-Tenant"), Country: request.Header.Get("X-Planext4u-Country"), Subject: request.Header.Get("X-Planext4u-Subject")}
	allowed := false
	for _, role := range strings.FieldsFunc(request.Header.Get("X-Planext4u-Roles"), func(r rune) bool { return r == ',' || r == ' ' }) {
		if role == "CUSTOMER" {
			allowed = true
		}
	}
	if !allowed {
		return Scope{}, ErrForbidden
	}
	if !validScope(scope) {
		return Scope{}, ErrInvalid
	}
	return scope, nil
}
func decode(writer http.ResponseWriter, request *http.Request, value any, max int64) bool {
	defer request.Body.Close()
	decoder := json.NewDecoder(http.MaxBytesReader(writer, request.Body, max))
	decoder.DisallowUnknownFields()
	if decoder.Decode(value) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		problem(writer, request, ErrInvalid)
		return false
	}
	return true
}
func (handler *Handler) start(writer http.ResponseWriter, request *http.Request) {
	scope, err := ownerScope(request)
	if err != nil {
		problem(writer, request, err)
		return
	}
	var input struct {
		LegalName string `json:"legal_name"`
	}
	if !decode(writer, request, &input, 4096) {
		return
	}
	value, err := handler.service.Start(request.Context(), scope, request.Header.Get("Idempotency-Key"), input.LegalName)
	if err != nil {
		problem(writer, request, err)
		return
	}
	write(writer, http.StatusCreated, value)
}
func (handler *Handler) current(writer http.ResponseWriter, request *http.Request) {
	scope, err := ownerScope(request)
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
	scope, err := ownerScope(request)
	if err != nil {
		problem(writer, request, err)
		return
	}
	var input struct{}
	if !decode(writer, request, &input, 1024) {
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
	status, code, message := http.StatusInternalServerError, "OWNER_VERIFICATION_FAILED", "Owner verification could not be completed."
	switch {
	case errors.Is(err, ErrInvalid):
		status, code, message = 422, "OWNER_VERIFICATION_INVALID", "Check the legal name and verification request."
	case errors.Is(err, ErrForbidden):
		status, code, message = 403, "OWNER_VERIFICATION_FORBIDDEN", "Owner verification is unavailable for this account."
	case errors.Is(err, ErrNotFound):
		status, code, message = 404, "OWNER_VERIFICATION_NOT_FOUND", "Owner verification was not found."
	case errors.Is(err, ErrConflict):
		status, code, message = 409, "OWNER_VERIFICATION_CONFLICT", "Owner verification changed. Refresh before retrying."
	case errors.Is(err, ErrUnavailable):
		status, code, message = 503, "OWNER_VERIFICATION_UNAVAILABLE", "Owner verification is temporarily unavailable. Retry later."
	}
	correlation := request.Header.Get("X-Correlation-ID")
	if correlation == "" {
		correlation = "unavailable"
	}
	write(writer, status, map[string]any{"error": map[string]any{"code": code, "message": message, "correlation_id": correlation, "retryable": status >= 500, "field_errors": []any{}, "details": map[string]any{}}})
}
