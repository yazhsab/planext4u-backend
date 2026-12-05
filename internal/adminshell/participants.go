package adminshell

import (
	"context"
	"errors"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/participants"
	"net/http"
	"strconv"
)

type ParticipantReader interface {
	List(context.Context, string, string, string, int) (participants.Workspace, error)
	History(context.Context, string, string, string) ([]participants.Event, error)
}

func (h *Handler) participantsWorkspace(w http.ResponseWriter, r *http.Request) {
	session, _, ok := h.authorize(w, r, adminops.CapabilityPolicy)
	if !ok {
		return
	}
	limit, err := strconv.Atoi(defaultString(r.URL.Query().Get("limit"), "100"))
	if err != nil || limit < 1 || limit > 500 {
		writeProblem(w, r, http.StatusUnprocessableEntity, "PARTICIPANT_FILTER_INVALID", "Choose a page size between 1 and 500.")
		return
	}
	view, err := h.participants.List(r.Context(), session.Principal.TenantID, session.Principal.SelectedCountry, r.URL.Query().Get("cursor"), limit)
	if err != nil {
		h.participantError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}
func (h *Handler) participantHistory(w http.ResponseWriter, r *http.Request) {
	session, _, ok := h.authorize(w, r, adminops.CapabilityPolicy)
	if !ok {
		return
	}
	events, err := h.participants.History(r.Context(), session.Principal.TenantID, session.Principal.SelectedCountry, r.PathValue("identity_id"))
	if err != nil {
		h.participantError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": events})
}
func (h *Handler) participantError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, participants.ErrInvalid) {
		writeProblem(w, r, http.StatusUnprocessableEntity, "PARTICIPANT_FILTER_INVALID", "Check the participant reference and filters.")
		return
	}
	writeProblem(w, r, http.StatusServiceUnavailable, "PARTICIPANTS_UNAVAILABLE", "Participant records could not be loaded. Try again.")
}
