package adminshell

import (
	"context"
	"errors"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/qcommerce"
	"net/http"
	"strconv"
)

type FacilityReader interface {
	Facilities(context.Context, string, string, string, int) (qcommerce.FacilityPage, error)
	FacilityStock(context.Context, string, string, string, string, int) (qcommerce.StockPage, error)
	StockLedger(context.Context, string, string, string, int64, int) (qcommerce.StockLedgerPage, error)
}

func (h *Handler) facilitiesPage(w http.ResponseWriter, r *http.Request) {
	session, _, ok := h.authorize(w, r, adminops.CapabilityCountry)
	if !ok {
		return
	}
	limit, ok := facilityLimit(w, r)
	if !ok {
		return
	}
	view, err := h.facilities.Facilities(r.Context(), session.Principal.TenantID, session.Principal.SelectedCountry, r.URL.Query().Get("cursor"), limit)
	if err != nil {
		facilityProblem(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}
func (h *Handler) facilityStock(w http.ResponseWriter, r *http.Request) {
	session, _, ok := h.authorize(w, r, adminops.CapabilityCountry)
	if !ok {
		return
	}
	limit, ok := facilityLimit(w, r)
	if !ok {
		return
	}
	view, err := h.facilities.FacilityStock(r.Context(), session.Principal.TenantID, session.Principal.SelectedCountry, r.PathValue("facility_id"), r.URL.Query().Get("cursor"), limit)
	if err != nil {
		facilityProblem(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}
func (h *Handler) facilityStockLedger(w http.ResponseWriter, r *http.Request) {
	session, _, ok := h.authorize(w, r, adminops.CapabilityCountry)
	if !ok {
		return
	}
	limit, ok := facilityLimit(w, r)
	if !ok {
		return
	}
	cursor, err := strconv.ParseInt(defaultString(r.URL.Query().Get("cursor"), "0"), 10, 64)
	if err != nil || cursor < 0 {
		writeProblem(w, r, http.StatusUnprocessableEntity, "FACILITY_FILTER_INVALID", "Use a valid stock-ledger cursor.")
		return
	}
	view, err := h.facilities.StockLedger(r.Context(), session.Principal.TenantID, session.Principal.SelectedCountry, r.PathValue("facility_id"), cursor, limit)
	if err != nil {
		facilityProblem(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}
func facilityLimit(w http.ResponseWriter, r *http.Request) (int, bool) {
	limit, err := strconv.Atoi(defaultString(r.URL.Query().Get("limit"), "100"))
	if err != nil || limit < 1 || limit > 500 {
		writeProblem(w, r, http.StatusUnprocessableEntity, "FACILITY_FILTER_INVALID", "Choose a page size between 1 and 500.")
		return 0, false
	}
	return limit, true
}
func facilityProblem(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, qcommerce.ErrInvalid) {
		writeProblem(w, r, http.StatusUnprocessableEntity, "FACILITY_FILTER_INVALID", "Check the facility reference and page filters.")
		return
	}
	writeProblem(w, r, http.StatusServiceUnavailable, "FACILITY_UNAVAILABLE", "Facility authority could not be verified. Try again.")
}
