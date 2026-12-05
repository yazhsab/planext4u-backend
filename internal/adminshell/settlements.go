package adminshell

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/fulfillment"
)

type SettlementReader interface {
	PayoutWorkspace(context.Context, string, string, string, int) (fulfillment.PayoutPage, error)
	GetPayout(context.Context, string, string, string) (fulfillment.Payout, error)
}

func (h *Handler) settlementPayouts(w http.ResponseWriter, r *http.Request) {
	session, _, ok := h.authorize(w, r, adminops.CapabilitySettlement)
	if !ok {
		return
	}
	limit, err := strconv.Atoi(defaultString(r.URL.Query().Get("limit"), "100"))
	if err != nil || limit < 1 || limit > 500 {
		writeProblem(w, r, http.StatusUnprocessableEntity, "SETTLEMENT_FILTER_INVALID", "Choose a page size between 1 and 500.")
		return
	}
	view, err := h.settlements.PayoutWorkspace(r.Context(), session.Principal.TenantID, session.Principal.SelectedCountry, r.URL.Query().Get("cursor"), limit)
	if err != nil {
		settlementProblem(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}
func (h *Handler) settlementPayout(w http.ResponseWriter, r *http.Request) {
	session, _, ok := h.authorize(w, r, adminops.CapabilitySettlement)
	if !ok {
		return
	}
	view, err := h.settlements.GetPayout(r.Context(), session.Principal.TenantID, session.Principal.SelectedCountry, r.PathValue("payout_id"))
	if err != nil {
		settlementProblem(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}
func settlementProblem(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, fulfillment.ErrInvalidRequest) {
		writeProblem(w, r, http.StatusUnprocessableEntity, "SETTLEMENT_FILTER_INVALID", "Check the payout reference and page filters.")
		return
	}
	if errors.Is(err, fulfillment.ErrNotFound) {
		writeProblem(w, r, http.StatusNotFound, "SETTLEMENT_NOT_FOUND", "The payout is not available in the selected country.")
		return
	}
	writeProblem(w, r, http.StatusServiceUnavailable, "SETTLEMENTS_UNAVAILABLE", "Payout records could not be verified. Try again.")
}
