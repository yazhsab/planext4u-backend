package adminshell

import (
	"context"
	"errors"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/audiences"
	"net/http"
	"strconv"
)

type AudienceReader interface {
	List(context.Context, string, string, string, int) (audiences.Workspace, error)
	Members(context.Context, string, string, string, string, int) (audiences.MemberPage, error)
}

func (h *Handler) audienceWorkspace(w http.ResponseWriter, r *http.Request) {
	session, _, ok := h.authorize(w, r, adminops.CapabilityPolicy)
	if !ok {
		return
	}
	limit, ok := audiencePageSize(w, r)
	if !ok {
		return
	}
	view, err := h.audiences.List(r.Context(), session.Principal.TenantID, session.Principal.SelectedCountry, r.URL.Query().Get("cursor"), limit)
	if err != nil {
		audienceProblem(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}
func (h *Handler) audienceMembers(w http.ResponseWriter, r *http.Request) {
	session, _, ok := h.authorize(w, r, adminops.CapabilityPolicy)
	if !ok {
		return
	}
	limit, ok := audiencePageSize(w, r)
	if !ok {
		return
	}
	view, err := h.audiences.Members(r.Context(), session.Principal.TenantID, session.Principal.SelectedCountry, r.PathValue("audience_id"), r.URL.Query().Get("cursor"), limit)
	if err != nil {
		audienceProblem(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}
func audiencePageSize(w http.ResponseWriter, r *http.Request) (int, bool) {
	limit, err := strconv.Atoi(defaultString(r.URL.Query().Get("limit"), "100"))
	if err != nil || limit < 1 || limit > 500 {
		writeProblem(w, r, http.StatusUnprocessableEntity, "AUDIENCE_FILTER_INVALID", "Choose a page size between 1 and 500.")
		return 0, false
	}
	return limit, true
}
func audienceProblem(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, audiences.ErrInvalid):
		writeProblem(w, r, http.StatusUnprocessableEntity, "AUDIENCE_FILTER_INVALID", "Check the audience reference and page filters.")
	case errors.Is(err, audiences.ErrNotFound):
		writeProblem(w, r, http.StatusNotFound, "AUDIENCE_NOT_FOUND", "The audience was not found in this country.")
	case errors.Is(err, audiences.ErrConflict):
		writeProblem(w, r, http.StatusConflict, "AUDIENCE_REFRESH_REQUIRED", "The audience definition changed and its membership is being refreshed.")
	default:
		writeProblem(w, r, http.StatusServiceUnavailable, "AUDIENCE_UNAVAILABLE", "Audience records could not be verified. Try again.")
	}
}
