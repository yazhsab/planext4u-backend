package adminshell

import (
	"context"
	"errors"
	"net/http"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/franchise"
)

type RetainedReturnReader interface {
	PreviewRetainedReturn(context.Context, string, string, string) (franchise.RetainedReturnPreview, error)
	RetainedReturnJobs(context.Context, string, string) ([]franchise.RetainedReturnJob, error)
	RetainedReturnsEnabled() bool
}

type RetainedReturnWorkspace struct {
	Enabled bool                          `json:"enabled"`
	Jobs    []franchise.RetainedReturnJob `json:"jobs"`
}

func (h *Handler) retainedReturnJobs(w http.ResponseWriter, r *http.Request) {
	session, _, ok := h.authorize(w, r, adminops.CapabilityFranchise)
	if !ok {
		return
	}
	if r.URL.RawQuery != "" {
		h.retainedReturnError(w, r, franchise.ErrInvalid)
		return
	}
	jobs, err := h.retainedReturns.RetainedReturnJobs(r.Context(), session.Principal.TenantID, session.Principal.SelectedCountry)
	if err != nil {
		h.retainedReturnError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, RetainedReturnWorkspace{Enabled: h.retainedReturns.RetainedReturnsEnabled(), Jobs: jobs})
}

func (h *Handler) retainedReturnPreview(w http.ResponseWriter, r *http.Request) {
	session, _, ok := h.authorize(w, r, adminops.CapabilityFranchise)
	if !ok {
		return
	}
	id := r.PathValue("source_id")
	parsed, err := uuid.Parse(id)
	if r.URL.RawQuery != "" || err != nil || parsed == uuid.Nil || parsed.String() != id {
		h.retainedReturnError(w, r, franchise.ErrInvalid)
		return
	}
	preview, err := h.retainedReturns.PreviewRetainedReturn(r.Context(), session.Principal.TenantID, session.Principal.SelectedCountry, id)
	if err != nil {
		h.retainedReturnError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, preview)
}

func (h *Handler) retainedReturnError(w http.ResponseWriter, r *http.Request, err error) {
	status, code, message := http.StatusServiceUnavailable, "RETAINED_RETURNS_UNAVAILABLE", "Return accounting could not be verified. Try again."
	if errors.Is(err, franchise.ErrInvalid) {
		status, code, message = http.StatusUnprocessableEntity, "RETAINED_RETURN_REQUEST_INVALID", "Use a valid catalog order reference and the selected country."
	} else if errors.Is(err, franchise.ErrIncomplete) {
		status, code, message = http.StatusConflict, "RETAINED_SOURCE_REVIEW_REQUIRED", "Original purchase, approved costs and completed refund evidence must be verified before this source can be adjusted."
	}
	writeProblem(w, r, status, code, message)
}
