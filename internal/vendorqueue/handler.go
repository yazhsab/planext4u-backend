package vendorqueue

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/yazhsab/planext4u-backend/internal/booking"
	"github.com/yazhsab/planext4u-backend/internal/food"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

type Handler struct {
	service *Service
	carrier *CarrierBindingService
}

func NewHandler(service *Service) (http.Handler, error) {
	return NewHandlerWithCarrier(service, nil)
}

func NewHandlerWithCarrier(service *Service, carrier *CarrierBindingService) (http.Handler, error) {
	if service == nil {
		return nil, ErrInvalid
	}
	handler := &Handler{service: service, carrier: carrier}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/vendor/queue", handler.list)
	mux.HandleFunc("POST /v1/vendor/queue/{kind}/{id}/transition", handler.transition)
	if carrier != nil {
		mux.HandleFunc("GET "+carrierQueueRoute, handler.carrierHandoff)
		mux.HandleFunc("POST "+carrierQueueRoute, handler.bindCarrier)
	}
	return mux, nil
}

func hasQueueRole(request *http.Request, role string) bool {
	return slices.Contains(strings.FieldsFunc(request.Header.Get("X-Planext4u-Roles"), func(r rune) bool { return r == ',' || r == ' ' }), role)
}

func requestScope(request *http.Request) (Scope, error) {
	if !hasQueueRole(request, "VENDOR") && !hasQueueRole(request, "SERVICE_VENDOR") && !hasQueueRole(request, "RESTAURANT_VENDOR") {
		return Scope{}, ErrForbidden
	}
	return Scope{TenantID: request.Header.Get("X-Planext4u-Tenant"), Country: request.Header.Get("X-Planext4u-Country"), VendorID: request.Header.Get("X-Planext4u-Subject"), View: request.URL.Query().Get("view")}, nil
}

func queueRevision(values []string) (int64, error) {
	if len(values) != 1 {
		return 0, ErrInvalid
	}
	revision, err := strconv.ParseInt(strings.Trim(values[0], `"`), 10, 64)
	if err != nil || revision < 1 || values[0] != fmt.Sprintf(`"%d"`, revision) {
		return 0, ErrInvalid
	}
	return revision, nil
}
func (handler *Handler) list(writer http.ResponseWriter, request *http.Request) {
	scope, err := requestScope(request)
	if err != nil {
		problem(writer, request, err)
		return
	}
	limit := 100
	if raw := request.URL.Query().Get("limit"); raw != "" {
		limit, err = strconv.Atoi(raw)
		if err != nil {
			problem(writer, request, ErrInvalid)
			return
		}
	}
	value, err := handler.service.List(request.Context(), scope, request.URL.Query().Get("cursor"), limit)
	if err != nil {
		problem(writer, request, err)
		return
	}
	if handler.carrier != nil && hasQueueRole(request, "VENDOR") {
		for i := range value.Items {
			item := &value.Items[i]
			item.CarrierShipping = item.carrierEligible && item.Status == string(order.StatusReadyForHandover)
		}
	}
	write(writer, 200, value)
}
func (handler *Handler) transition(writer http.ResponseWriter, request *http.Request) {
	scope, err := requestScope(request)
	if err != nil {
		problem(writer, request, err)
		return
	}
	revision, err := queueRevision(request.Header.Values("If-Match"))
	if err != nil {
		problem(writer, request, err)
		return
	}
	defer request.Body.Close()
	decoder := json.NewDecoder(http.MaxBytesReader(writer, request.Body, 4096))
	decoder.DisallowUnknownFields()
	var input Command
	if decoder.Decode(&input) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		problem(writer, request, ErrInvalid)
		return
	}
	value, replay, err := handler.service.Transition(request.Context(), scope, request.Header.Get("Idempotency-Key"), request.PathValue("kind"), request.PathValue("id"), revision, input)
	if err != nil {
		problem(writer, request, err)
		return
	}
	writer.Header().Set("ETag", fmt.Sprintf(`"%d"`, value.Revision))
	if replay {
		writer.Header().Set("Idempotency-Replayed", "true")
	}
	write(writer, 200, value)
}

// LegacyHandler retires independent supply.work_items in the production runtime.
// It never pretends a legacy state update changed a customer order or booking.
func LegacyHandler(writer http.ResponseWriter, request *http.Request) {
	writeProblem(writer, request, 410, "VENDOR_QUEUE_UPGRADE_REQUIRED", "Update the app to use the authoritative vendor queue.")
}
func write(writer http.ResponseWriter, status int, value any) {
	writer.Header().Set("Content-Type", "application/json")
	writer.Header().Set("Cache-Control", "no-store")
	writer.WriteHeader(status)
	_ = json.NewEncoder(writer).Encode(value)
}
func problem(writer http.ResponseWriter, request *http.Request, err error) {
	status, code, message := 500, "VENDOR_QUEUE_FAILED", "The vendor queue could not be updated."
	switch {
	case errors.Is(err, ErrForbidden), errors.Is(err, booking.ErrForbidden), errors.Is(err, food.ErrForbidden):
		status, code, message = 403, "VENDOR_QUEUE_FORBIDDEN", "Approved vendor access is required."
	case errors.Is(err, ErrNotFound), errors.Is(err, booking.ErrBookingNotFound), errors.Is(err, food.ErrNotFound), errors.Is(err, order.ErrOrderNotFound):
		status, code, message = 404, "VENDOR_QUEUE_NOT_FOUND", "The queue item was not found."
	case errors.Is(err, ErrInvalid), errors.Is(err, booking.ErrInvalidRequest), errors.Is(err, food.ErrInvalidRequest), errors.Is(err, order.ErrInvalidRequest):
		status, code, message = 422, "VENDOR_QUEUE_INVALID", "Check the action and required fields."
	case errors.Is(err, ErrConflict), errors.Is(err, order.ErrRevisionConflict), errors.Is(err, order.ErrIdempotencyConflict), errors.Is(err, order.ErrInvalidTransition), errors.Is(err, booking.ErrRevisionConflict), errors.Is(err, booking.ErrIdempotencyConflict), errors.Is(err, booking.ErrInvalidTransition), errors.Is(err, food.ErrConflict), errors.Is(err, food.ErrIdempotencyConflict), errors.Is(err, food.ErrInvalidTransition):
		status, code, message = 409, "VENDOR_QUEUE_CONFLICT", "The source changed. Refresh before retrying."
	case errors.Is(err, booking.ErrOTPInvalid):
		status, code, message = 422, "SERVICE_START_OTP_INVALID", "The customer start code is incorrect or expired."
	case errors.Is(err, booking.ErrAddressRequired):
		status, code, message = 422, "SERVICE_ADDRESS_REQUIRED", "A verified service destination is required. Contact support before travelling."
	case errors.Is(err, media.ErrNotFound), errors.Is(err, media.ErrExpired), errors.Is(err, media.ErrConflict), errors.Is(err, media.ErrInvalidRequest), errors.Is(err, booking.ErrEvidenceRequired):
		status, code, message = 422, "SERVICE_EVIDENCE_INVALID", "Ready private completion evidence for this booking is required."
	case errors.Is(err, ErrUnavailable), errors.Is(err, media.ErrDependency):
		status, code, message = 503, "VENDOR_QUEUE_UNAVAILABLE", "The source service is temporarily unavailable. Retry later."
	}
	writeProblem(writer, request, status, code, message)
}
func writeProblem(writer http.ResponseWriter, request *http.Request, status int, code, message string) {
	correlation := request.Header.Get("X-Correlation-ID")
	if correlation == "" {
		correlation = "unavailable"
	}
	write(writer, status, map[string]any{"error": map[string]any{"code": code, "message": message, "correlation_id": correlation, "retryable": status >= 500, "field_errors": []any{}, "details": map[string]any{}}})
}
