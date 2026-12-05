package vendorqueue

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
)

const carrierQueueRoute = "/v1/vendor/queue/PRODUCT/{id}/carrier"

func (handler *Handler) carrierHandoff(writer http.ResponseWriter, request *http.Request) {
	scope, err := carrierRequestScope(request)
	if err != nil {
		problem(writer, request, err)
		return
	}
	query, err := url.ParseQuery(request.URL.RawQuery)
	if err != nil || len(query) != 0 && (len(query) != 1 || len(query["shipment_id"]) != 1) {
		problem(writer, request, ErrInvalid)
		return
	}
	revision, err := queueRevision(request.Header.Values("If-Match"))
	if err != nil {
		problem(writer, request, err)
		return
	}
	value, err := handler.carrier.CarrierHandoff(request.Context(), scope, CarrierBindingRequest{
		OrderID: request.PathValue("id"), ShipmentID: query.Get("shipment_id"), ExpectedRevision: revision,
	})
	if err != nil {
		problem(writer, request, err)
		return
	}
	write(writer, http.StatusOK, value)
}

func (handler *Handler) bindCarrier(writer http.ResponseWriter, request *http.Request) {
	scope, err := carrierRequestScope(request)
	if err != nil {
		problem(writer, request, err)
		return
	}
	revision, err := queueRevision(request.Header.Values("If-Match"))
	keys := request.Header.Values("Idempotency-Key")
	if err != nil || request.URL.RawQuery != "" || len(keys) != 1 || !queueCommandKey.MatchString(keys[0]) {
		problem(writer, request, ErrInvalid)
		return
	}
	defer request.Body.Close()
	decoder := json.NewDecoder(http.MaxBytesReader(writer, request.Body, 1024))
	decoder.DisallowUnknownFields()
	var input struct {
		ApprovalID string `json:"approval_id"`
		ShipmentID string `json:"shipment_id,omitempty"`
	}
	if decoder.Decode(&input) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		problem(writer, request, ErrInvalid)
		return
	}
	bound, err := handler.carrier.BindApprovedCarrier(request.Context(), scope, CarrierBindingRequest{
		OrderID: request.PathValue("id"), ShipmentID: input.ShipmentID, ApprovalID: input.ApprovalID, ExpectedRevision: revision,
	})
	if err != nil {
		problem(writer, request, err)
		return
	}
	if bound.Replayed {
		writer.Header().Set("Idempotency-Replayed", "true")
	}
	write(writer, http.StatusOK, bound)
}

func carrierRequestScope(request *http.Request) (Scope, error) {
	if !hasQueueRole(request, "VENDOR") {
		return Scope{}, ErrForbidden
	}
	return requestScope(request)
}
