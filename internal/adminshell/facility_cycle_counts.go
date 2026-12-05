package adminshell

import (
	"context"
	"net/http"
	"strconv"

	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/qcommerce"
)

type FacilityCycleCountReader interface {
	CycleCounts(context.Context, string, string, string, int64, int) (qcommerce.CycleCountPage, error)
}

// RegisterFacilityCycleCountRoutes exposes only a typed, session-scoped read.
// Mutations use the existing independently approved operation boundary.
func RegisterFacilityCycleCountRoutes(mux *http.ServeMux, h *Handler, reader FacilityCycleCountReader) {
	if mux == nil || h == nil || reader == nil {
		return
	}
	mux.HandleFunc("GET /admin/api/v1/organization/facilities/{facility_id}/cycle-counts", func(w http.ResponseWriter, r *http.Request) {
		session, _, ok := h.authorize(w, r, adminops.CapabilityCountry)
		if !ok {
			return
		}
		limit, e := strconv.Atoi(defaultString(r.URL.Query().Get("limit"), "100"))
		if e != nil || limit < 1 || limit > 100 {
			writeProblem(w, r, 422, "FACILITY_COUNT_FILTER_INVALID", "Choose a page size between 1 and 100.")
			return
		}
		cursor, e := strconv.ParseInt(defaultString(r.URL.Query().Get("cursor"), "0"), 10, 64)
		if e != nil || cursor < 0 {
			writeProblem(w, r, 422, "FACILITY_COUNT_FILTER_INVALID", "Use a valid physical-count cursor.")
			return
		}
		page, e := reader.CycleCounts(r.Context(), session.Principal.TenantID, session.Principal.SelectedCountry, r.PathValue("facility_id"), cursor, limit)
		if e != nil {
			facilityProblem(w, r, e)
			return
		}
		writeJSON(w, http.StatusOK, page)
	})
}
