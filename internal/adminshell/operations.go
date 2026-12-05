package adminshell

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/yazhsab/planext4u-backend/internal/adminops"
)

func (handler *Handler) listOperations(writer http.ResponseWriter, request *http.Request) {
	session, capabilities, ok := handler.authorize(writer, request, CapabilityOperationsRead)
	if !ok {
		return
	}
	changes, err := handler.operations.List(operationPrincipal(session.Principal, capabilities))
	if err != nil {
		handler.writeOperationError(writer, request, err)
		return
	}
	writeJSON(writer, http.StatusOK, map[string]any{"changes": changes})
}

func (handler *Handler) submitOperation(writer http.ResponseWriter, request *http.Request) {
	session, capabilities, ok := handler.authorize(writer, request, CapabilityOperationsRead)
	if !ok {
		return
	}
	if !handler.csrfAllowed(request, session.CSRFToken) {
		writeProblem(writer, request, http.StatusForbidden, "ADMIN_CSRF_INVALID", "The request safety token is invalid. Refresh and try again.")
		return
	}
	var input struct {
		Domain   adminops.Domain `json:"domain"`
		Action   string          `json:"action"`
		TargetID string          `json:"target_id"`
		Reason   string          `json:"reason"`
		Payload  json.RawMessage `json:"payload"`
	}
	if !decodeJSON(request, &input) {
		writeProblem(writer, request, http.StatusUnprocessableEntity, "ADMIN_OPERATION_INVALID", "Check the operation details and try again.")
		return
	}
	command := adminops.Command{
		Domain: input.Domain, Action: input.Action, TargetID: input.TargetID, Reason: input.Reason,
		CorrelationID: request.Header.Get("X-Correlation-ID"),
	}
	if len(input.Payload) != 0 {
		decoder := json.NewDecoder(bytes.NewReader(input.Payload))
		if command.HasExactPayloadNumbers() {
			decoder.UseNumber()
		}
		if decoder.Decode(&command.Payload) != nil {
			writeProblem(writer, request, http.StatusUnprocessableEntity, "ADMIN_OPERATION_INVALID", "Check the operation details and try again.")
			return
		}
	}
	bindOperationAudit(request, command)
	change, err := handler.operations.Submit(operationPrincipal(session.Principal, capabilities), command)
	if err != nil {
		handler.writeOperationError(writer, request, err)
		return
	}
	writeJSON(writer, http.StatusCreated, change)
}

func (handler *Handler) approveOperation(writer http.ResponseWriter, request *http.Request) {
	session, capabilities, ok := handler.authorize(writer, request, CapabilityOperationsRead)
	if !ok {
		return
	}
	if !handler.csrfAllowed(request, session.CSRFToken) {
		writeProblem(writer, request, http.StatusForbidden, "ADMIN_CSRF_INVALID", "The request safety token is invalid. Refresh and try again.")
		return
	}
	var input struct {
		ExpectedRevision int64 `json:"expected_revision"`
	}
	if !decodeJSON(request, &input) {
		writeProblem(writer, request, http.StatusUnprocessableEntity, "ADMIN_OPERATION_INVALID", "Check the approval details and try again.")
		return
	}
	change, err := handler.operations.Approve(operationPrincipal(session.Principal, capabilities), request.PathValue("change_id"), input.ExpectedRevision)
	if err != nil {
		handler.writeOperationError(writer, request, err)
		return
	}
	writeJSON(writer, http.StatusOK, change)
}

func (handler *Handler) rejectOperation(writer http.ResponseWriter, request *http.Request) {
	session, capabilities, ok := handler.authorize(writer, request, CapabilityOperationsRead)
	if !ok {
		return
	}
	if !handler.csrfAllowed(request, session.CSRFToken) {
		writeProblem(writer, request, http.StatusForbidden, "ADMIN_CSRF_INVALID", "The request safety token is invalid. Refresh and try again.")
		return
	}
	var input struct {
		ExpectedRevision int64  `json:"expected_revision"`
		Reason           string `json:"reason"`
	}
	if !decodeJSON(request, &input) {
		writeProblem(writer, request, http.StatusUnprocessableEntity, "ADMIN_OPERATION_INVALID", "Check the rejection details and try again.")
		return
	}
	change, err := handler.operations.Reject(operationPrincipal(session.Principal, capabilities), request.PathValue("change_id"), input.ExpectedRevision, input.Reason)
	if err != nil {
		handler.writeOperationError(writer, request, err)
		return
	}
	writeJSON(writer, http.StatusOK, change)
}

func (handler *Handler) operationsAudit(writer http.ResponseWriter, request *http.Request) {
	session, capabilities, ok := handler.authorize(writer, request, adminops.CapabilityReporting)
	if !ok {
		return
	}
	events, err := handler.operations.Audit(operationPrincipal(session.Principal, capabilities))
	if err != nil {
		handler.writeOperationError(writer, request, err)
		return
	}
	writeJSON(writer, http.StatusOK, map[string]any{"events": events})
}

func operationPrincipal(principal Principal, capabilities map[string]bool) adminops.Principal {
	return adminops.Principal{
		TenantID: principal.TenantID, Country: principal.SelectedCountry, SubjectID: principal.SubjectID,
		Capabilities: capabilities, AuthMethods: append([]string(nil), principal.AuthMethods...),
		Roles:           roleStrings(principal.Roles),
		AuthenticatedAt: principal.AuthenticatedAt,
	}
}

func (handler *Handler) writeOperationError(writer http.ResponseWriter, request *http.Request, err error) {
	switch {
	case errors.Is(err, adminops.ErrAuthorizationUnavailable):
		writeProblem(writer, request, http.StatusServiceUnavailable, "ADMIN_AUTHORIZATION_UNAVAILABLE", "Administrative access could not be verified. Try again.")
	case errors.Is(err, adminops.ErrForbidden):
		writeProblem(writer, request, http.StatusForbidden, "ADMIN_OPERATION_FORBIDDEN", "This administrator cannot perform the requested operation.")
	case errors.Is(err, adminops.ErrFreshMFARequired):
		writeProblem(writer, request, http.StatusForbidden, "ADMIN_FRESH_MFA_REQUIRED", "Re-authenticate with multi-factor authentication to continue.")
	case errors.Is(err, adminops.ErrFourEyesRequired):
		writeProblem(writer, request, http.StatusConflict, "ADMIN_FOUR_EYES_REQUIRED", "A different authorized administrator must approve this change.")
	case errors.Is(err, adminops.ErrChangeNotFound):
		writeProblem(writer, request, http.StatusNotFound, "ADMIN_CHANGE_NOT_FOUND", "The requested change is not available in this country context.")
	case errors.Is(err, adminops.ErrRevisionConflict):
		writeProblem(writer, request, http.StatusConflict, "ADMIN_CHANGE_STALE", "The change was updated by another administrator. Refresh and try again.")
	case errors.Is(err, adminops.ErrInvalidState):
		writeProblem(writer, request, http.StatusConflict, "ADMIN_CHANGE_STATE_INVALID", "The change is no longer awaiting approval.")
	case errors.Is(err, adminops.ErrErasureExecutionBlocked):
		writeProblem(writer, request, http.StatusConflict, "ERASURE_EXECUTION_BLOCKED", "Current policy, retention, account deletion status or a hold blocks this erasure, or a receipt already exists.")
	case errors.Is(err, adminops.ErrVendorBankPendingPayout):
		writeProblem(writer, request, http.StatusConflict, "VENDOR_BANK_PAYOUT_PENDING", "An existing payout must be resolved before the vendor bank destination can change.")
	case errors.Is(err, adminops.ErrCarrierApprovalEvidence):
		writeProblem(writer, request, http.StatusConflict, "CARRIER_CONSIGNMENT_EVIDENCE_REQUIRED", "The current verified evidence must match the reviewed consignment before approval.")
	case errors.Is(err, adminops.ErrVendorBankFreshEvidence):
		writeProblem(writer, request, http.StatusConflict, "VENDOR_BANK_REPLACEMENT_REFRESH_REQUIRED", "Ask the vendor to refresh the verification for this exact proposal before approval.")
	case errors.Is(err, adminops.ErrAdCashEvidence):
		writeProblem(writer, request, http.StatusConflict, "ADVERTISING_CASH_EVIDENCE_MISMATCH", "The publisher and bank evidence did not match the cash reconciliation requirements.")
	case errors.Is(err, adminops.ErrAdGeographyEvidence):
		writeProblem(writer, request, http.StatusConflict, "ADVERTISING_GEOGRAPHY_EVIDENCE_MISMATCH", "The verified postal allocation must match the original credit and every current settled debit.")
	case errors.Is(err, adminops.ErrAdGeographyConflict):
		writeProblem(writer, request, http.StatusConflict, "ADVERTISING_GEOGRAPHY_STALE", "The allocation revision or evidence changed. Refresh its history before creating another proposal.")
	case errors.Is(err, adminops.ErrAdCashConflict):
		writeProblem(writer, request, http.StatusConflict, "ADVERTISING_CASH_ALREADY_RECONCILED", "This evidence cannot be recorded again. Review the existing receipts and proposal.")
	case errors.Is(err, adminops.ErrExecutionFailed):
		writeProblem(writer, request, http.StatusServiceUnavailable, "ADMIN_DOMAIN_EXECUTION_FAILED", "The owning service did not apply the operation. It remains safe to retry.")
	default:
		writeProblem(writer, request, http.StatusUnprocessableEntity, "ADMIN_OPERATION_INVALID", "Check the operation details and try again.")
	}
}
