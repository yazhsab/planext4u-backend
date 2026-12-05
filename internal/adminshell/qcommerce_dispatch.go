package adminshell

import (
	"context"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/qcommercedispatch"
	"net/http"
)

type QCommerceDispatchReader interface {
	Workspace(context.Context, string, string) (qcommercedispatch.Workspace, error)
}

func (h *Handler) qcommerceDispatchWorkspace(w http.ResponseWriter, r *http.Request) {
	session, _, ok := h.authorize(w, r, adminops.CapabilitySettlement)
	if !ok {
		return
	}
	view, err := h.qcommerceDispatch.Workspace(r.Context(), session.Principal.TenantID, session.Principal.SelectedCountry)
	if err != nil {
		writeProblem(w, r, http.StatusServiceUnavailable, "DISPATCH_POLICY_UNAVAILABLE", "Warehouse dispatch policies could not be verified. Try again.")
		return
	}
	writeJSON(w, http.StatusOK, view)
}
