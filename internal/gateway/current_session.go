package gateway

import (
	"context"
	"errors"
	"github.com/yazhsab/planext4u-backend/internal/sessionauthority"
	"net/http"
	"time"
)

type CurrentSessionAuthority interface {
	Check(context.Context, sessionauthority.Scope) (sessionauthority.Decision, error)
}

func (h *Handler) currentSession(w http.ResponseWriter, r *http.Request, p Principal) (Principal, bool) {
	if h.config.SessionAuthority == nil {
		if !h.config.RequireCurrentSession {
			return p, true
		}
		writeProblem(w, r, http.StatusServiceUnavailable, "SESSION_AUTHORITY_UNAVAILABLE", "Current session authority is temporarily unavailable.", true)
		return Principal{}, false
	}
	scope := sessionauthority.Scope{TenantID: p.TenantID, SubjectID: p.Subject, SessionID: p.SessionID, Country: p.Country}
	decision, e := h.config.SessionAuthority.Check(r.Context(), scope)
	if errors.Is(e, sessionauthority.ErrDenied) {
		writeProblem(w, r, http.StatusUnauthorized, "AUTHENTICATION_REVOKED", "The session is no longer active. Sign in again.", false)
		return Principal{}, false
	}
	if e != nil || !decision.Allowed || decision.Scope != scope || !sessionauthority.RolesValid(decision.Roles) || !time.Now().Before(decision.ValidUntil) {
		writeProblem(w, r, http.StatusServiceUnavailable, "SESSION_AUTHORITY_UNAVAILABLE", "Current session authority is temporarily unavailable.", true)
		return Principal{}, false
	}
	current := map[string]bool{}
	for _, role := range decision.Roles {
		current[role] = true
	}
	roles := []string{}
	for _, role := range p.Roles {
		if current[role] {
			roles = append(roles, role)
		}
	}
	if len(roles) == 0 {
		writeProblem(w, r, http.StatusUnauthorized, "AUTHENTICATION_REVOKED", "The session roles changed. Sign in again.", false)
		return Principal{}, false
	}
	p.Roles = roles
	return p, true
}
