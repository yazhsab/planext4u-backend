package adminshell

import (
	"context"
	"errors"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/classifiedgeo"
	"net/http"
	"strconv"
)

type ClassifiedGeographyReader interface {
	Areas(context.Context, string, string, string, int) (classifiedgeo.AreaPage, error)
	Options(context.Context, string, string, string, string, string, int) (classifiedgeo.OptionPage, error)
	Location(context.Context, string, string, string) (classifiedgeo.Location, error)
}

// RegisterClassifiedGeographyRoutes keeps the reader injectable without adding
// mutable service authority to user requests. All scopes come from the session.
func RegisterClassifiedGeographyRoutes(mux *http.ServeMux, h *Handler, reader ClassifiedGeographyReader) {
	mux.HandleFunc("GET /admin/api/v1/classified-geography/areas", func(w http.ResponseWriter, r *http.Request) {
		session, _, ok := h.authorize(w, r, adminops.CapabilityCountry)
		if !ok {
			return
		}
		limit, ok := classifiedAreaPageSize(w, r)
		if !ok {
			return
		}
		page, err := reader.Areas(r.Context(), session.Principal.TenantID, session.Principal.SelectedCountry, r.URL.Query().Get("cursor"), limit)
		if err != nil {
			classifiedAreaProblem(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, page)
	})
	mux.HandleFunc("GET /admin/api/v1/classified-geography/options", func(w http.ResponseWriter, r *http.Request) {
		session, _, ok := h.authorize(w, r, adminops.CapabilityCountry)
		if !ok {
			return
		}
		limit, ok := classifiedAreaPageSize(w, r)
		if !ok {
			return
		}
		q := r.URL.Query()
		page, err := reader.Options(r.Context(), session.Principal.TenantID, session.Principal.SelectedCountry, q.Get("kind"), q.Get("parent_id"), q.Get("cursor"), limit)
		if err != nil {
			classifiedAreaProblem(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, page)
	})
	mux.HandleFunc("GET /admin/api/v1/classified-geography/cities/{city_id}", func(w http.ResponseWriter, r *http.Request) {
		session, _, ok := h.authorize(w, r, adminops.CapabilityCountry)
		if !ok {
			return
		}
		view, err := reader.Location(r.Context(), session.Principal.TenantID, session.Principal.SelectedCountry, r.PathValue("city_id"))
		if err != nil {
			classifiedAreaProblem(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, view)
	})
}
func classifiedAreaPageSize(w http.ResponseWriter, r *http.Request) (int, bool) {
	limit, err := strconv.Atoi(defaultString(r.URL.Query().Get("limit"), "100"))
	if err != nil || limit < 1 || limit > 500 {
		writeProblem(w, r, 422, "CLASSIFIED_GEOGRAPHY_FILTER_INVALID", "Choose a page size between 1 and 500.")
		return 0, false
	}
	return limit, true
}
func classifiedAreaProblem(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, classifiedgeo.ErrInvalid):
		writeProblem(w, r, 422, "CLASSIFIED_GEOGRAPHY_FILTER_INVALID", "Check the area, country and page filters.")
	case errors.Is(err, classifiedgeo.ErrUnavailable):
		writeProblem(w, r, 404, "CLASSIFIED_GEOGRAPHY_NOT_FOUND", "No current geographic authority was found in this country.")
	default:
		writeProblem(w, r, 503, "CLASSIFIED_GEOGRAPHY_UNAVAILABLE", "Current geographic areas could not be loaded. Try again.")
	}
}
