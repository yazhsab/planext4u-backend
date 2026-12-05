package adminshell

import (
	"context"
	"net/http"

	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/onboardingreward"
	"github.com/yazhsab/planext4u-backend/internal/social"
)

type RegistrationRewardPolicyReader interface {
	Workspace(context.Context, string, string) (onboardingreward.Workspace, error)
}

type CreatorRewardPolicyReader interface {
	CreatorPolicyWorkspace(context.Context, string, string) (social.CreatorPolicyWorkspace, error)
}

func (h *Handler) registrationRewardPolicies(w http.ResponseWriter, r *http.Request) {
	session, _, ok := h.authorize(w, r, adminops.CapabilityPolicy)
	if !ok {
		return
	}
	view, err := h.registrationRewards.Workspace(r.Context(), session.Principal.TenantID, session.Principal.SelectedCountry)
	if err != nil {
		writeProblem(w, r, http.StatusServiceUnavailable, "REWARD_POLICY_UNAVAILABLE", "Reward policy could not be verified. Try again.")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, view)
}

func (h *Handler) creatorRewardPolicies(w http.ResponseWriter, r *http.Request) {
	session, _, ok := h.authorize(w, r, adminops.CapabilityPolicy)
	if !ok {
		return
	}
	view, err := h.creatorRewards.CreatorPolicyWorkspace(r.Context(), session.Principal.TenantID, session.Principal.SelectedCountry)
	if err != nil {
		writeProblem(w, r, http.StatusServiceUnavailable, "REWARD_POLICY_UNAVAILABLE", "Reward policy could not be verified. Try again.")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, view)
}
