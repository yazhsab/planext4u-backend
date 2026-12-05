package adminshell

import (
	"context"
	"net/http"

	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/supplierterms"
)

type SupplierPolicyReader interface {
	Workspace(context.Context, string, string) (supplierterms.Workspace, error)
}

func (h *Handler) supplierPolicyWorkspace(w http.ResponseWriter, r *http.Request) {
	session, _, ok := h.authorize(w, r, adminops.CapabilitySettlement)
	if !ok {
		return
	}
	view, err := h.supplierPolicies.Workspace(r.Context(), session.Principal.TenantID, session.Principal.SelectedCountry)
	if err != nil {
		writeProblem(w, r, http.StatusServiceUnavailable, "SUPPLIER_POLICIES_UNAVAILABLE", "Supplier settlement agreements could not be verified. Try again.")
		return
	}
	writeJSON(w, http.StatusOK, view)
}
