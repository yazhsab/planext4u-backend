package order

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// NewShipmentHandler exposes customer confirmation only. Merchant and rider
// transitions stay behind domain-authorized queue/delivery boundaries.
func NewShipmentHandler(service ShipmentOrders) (http.Handler, error) {
	if service == nil {
		return nil, ErrInvalidRequest
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/orders/{order_id}/shipments/{shipment_id}/confirm", func(writer http.ResponseWriter, request *http.Request) {
		scope := Scope{TenantID: request.Header.Get("X-Planext4u-Tenant"), Country: request.Header.Get("X-Planext4u-Country"), CustomerID: request.Header.Get("X-Planext4u-Subject")}
		customer := false
		for _, role := range strings.FieldsFunc(request.Header.Get("X-Planext4u-Roles"), func(r rune) bool { return r == ',' || r == ' ' }) {
			if role == "CUSTOMER" {
				customer = true
			}
		}
		if !customer || !postgresOrderScope(scope) {
			shipmentProblem(writer, request, 403, "SHIPMENT_FORBIDDEN", "Customer access is required.")
			return
		}
		raw := request.Header.Get("If-Match")
		revision, err := strconv.ParseInt(strings.Trim(raw, `"`), 10, 64)
		if err != nil || revision < 1 || raw != fmt.Sprintf(`"%d"`, revision) {
			shipmentProblem(writer, request, 422, "SHIPMENT_REQUEST_INVALID", "A quoted shipment revision is required.")
			return
		}
		defer request.Body.Close()
		var input map[string]json.RawMessage
		decoder := json.NewDecoder(http.MaxBytesReader(writer, request.Body, 1024))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&input) != nil || input == nil || len(input) != 0 || decoder.Decode(&struct{}{}) != io.EOF {
			shipmentProblem(writer, request, 422, "SHIPMENT_REQUEST_INVALID", "The confirmation body must be an empty object.")
			return
		}
		value, replayed, err := service.TransitionShipment(scope, request.Header.Get("Idempotency-Key"), request.PathValue("order_id"), request.PathValue("shipment_id"), revision, StatusCompleted, "CUSTOMER", "")
		if err != nil {
			status, code, message := 500, "SHIPMENT_UNAVAILABLE", "Shipment confirmation is temporarily unavailable."
			switch {
			case errors.Is(err, ErrOrderNotFound):
				status, code, message = 404, "SHIPMENT_NOT_FOUND", "The shipment was not found."
			case errors.Is(err, ErrInvalidRequest):
				status, code, message = 422, "SHIPMENT_REQUEST_INVALID", "Check the confirmation command."
			case errors.Is(err, ErrRevisionConflict), errors.Is(err, ErrIdempotencyConflict), errors.Is(err, ErrInvalidTransition):
				status, code, message = 409, "SHIPMENT_CONFLICT", "The shipment changed or is not ready for confirmation. Refresh before retrying."
			}
			shipmentProblem(writer, request, status, code, message)
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		writer.Header().Set("Cache-Control", "no-store")
		writer.Header().Set("ETag", fmt.Sprintf(`"%d"`, value.Revision))
		if replayed {
			writer.Header().Set("Idempotency-Replayed", "true")
		}
		_ = json.NewEncoder(writer).Encode(PublicResponse(value))
	})
	return mux, nil
}
func shipmentProblem(writer http.ResponseWriter, request *http.Request, status int, code, message string) {
	correlation := request.Header.Get("X-Correlation-ID")
	if correlation == "" {
		correlation = "unavailable"
	}
	writer.Header().Set("Content-Type", "application/json")
	writer.Header().Set("Cache-Control", "no-store")
	writer.WriteHeader(status)
	_ = json.NewEncoder(writer).Encode(map[string]any{"error": map[string]any{"code": code, "message": message, "correlation_id": correlation, "retryable": status >= 500, "field_errors": []any{}, "details": map[string]any{}}})
}
