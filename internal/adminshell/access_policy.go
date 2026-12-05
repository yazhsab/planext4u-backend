package adminshell

import (
	"context"
	"net/http"

	"github.com/yazhsab/planext4u-backend/internal/adminpolicy"
)

func (h *Handler) accessWorkspace(w http.ResponseWriter, r *http.Request) {
	session, _, ok := h.authorize(w, r, adminpolicy.CapabilityAccess)
	if !ok {
		return
	}
	workspace, err := h.policy.Workspace(r.Context(), session.Principal.TenantID, session.Principal.SelectedCountry)
	if err != nil {
		writeProblem(w, r, http.StatusServiceUnavailable, "ADMIN_POLICY_UNAVAILABLE", "Access settings could not be loaded. Try again.")
		return
	}
	writeJSON(w, http.StatusOK, workspace)
}

type PolicyReader interface {
	Evaluate(context.Context, string, string, string, []string) (adminpolicy.Access, error)
	Workspace(context.Context, string, string) (adminpolicy.Workspace, error)
}
type accessPolicyKey struct{}

func policyAccess(ctx context.Context) (adminpolicy.Access, bool) {
	v, ok := ctx.Value(accessPolicyKey{}).(adminpolicy.Access)
	return v, ok
}
func roleStrings(roles []Role) []string {
	result := make([]string, len(roles))
	for i, r := range roles {
		result[i] = string(r)
	}
	return result
}
func effectiveRoles(roles []string) []Role {
	result := make([]Role, len(roles))
	for i, r := range roles {
		result[i] = Role(r)
	}
	return result
}
