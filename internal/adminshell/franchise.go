package adminshell

import (
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"net/http"
)

func (h *Handler) franchiseWorkspace(w http.ResponseWriter, r *http.Request) {
	session, _, ok := h.authorize(w, r, adminops.CapabilityFranchise)
	if !ok {
		return
	}
	workspace, err := h.franchiseService.Workspace(r.Context(), session.Principal.TenantID, session.Principal.SelectedCountry)
	if err != nil {
		writeProblem(w, r, http.StatusServiceUnavailable, "FRANCHISE_UNAVAILABLE", "The franchise workspace is temporarily unavailable.")
		return
	}
	writeJSON(w, http.StatusOK, workspace)
}

func (h *Handler) franchisePayoutWorkspace(w http.ResponseWriter, r *http.Request) {
	session, _, ok := h.authorize(w, r, adminops.CapabilityFranchise)
	if !ok {
		return
	}
	workspace, err := h.franchisePayouts.Workspace(r.Context(), session.Principal.TenantID, session.Principal.SelectedCountry)
	if err != nil {
		writeProblem(w, r, http.StatusServiceUnavailable, "FRANCHISE_PAYOUTS_UNAVAILABLE", "Franchise payouts are temporarily unavailable.")
		return
	}
	writeJSON(w, http.StatusOK, workspace)
}
