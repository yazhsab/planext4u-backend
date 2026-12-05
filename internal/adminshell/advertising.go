package adminshell

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/adminpolicy"
	"github.com/yazhsab/planext4u-backend/internal/advertising"
	"io"
	"net/http"
	"strconv"
)

type AdvertisingReader interface {
	Workspace(context.Context, advertising.Scope) (advertising.Workspace, error)
	ImportReport(context.Context, advertising.ImportAuthorization, advertising.ImportInput) (advertising.ReportBatch, bool, error)
}

func (h *Handler) advertisingWorkspace(w http.ResponseWriter, r *http.Request) {
	session, _, ok := h.authorize(w, r, adminops.CapabilityPolicy)
	if !ok {
		return
	}
	if r.URL.RawQuery != "" {
		writeProblem(w, r, 422, "ADVERTISING_REQUEST_INVALID", "Use the selected country to view advertising.")
		return
	}
	view, e := h.advertising.Workspace(r.Context(), advertising.Scope{TenantID: session.Principal.TenantID, Country: session.Principal.SelectedCountry, ApplicationScope: "CUSTOMER"})
	if e != nil {
		h.advertisingError(w, r, e)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, view)
}
func (h *Handler) importAdvertisingReport(w http.ResponseWriter, r *http.Request) {
	session, _, ok := h.authorize(w, r, adminops.CapabilityPolicy)
	if !ok {
		return
	}
	access, live := policyAccess(r.Context())
	assurance := assuranceFor(session.Principal, h.clock())
	if !live || !access.Allows(adminpolicy.ProgramSetup, adminpolicy.Publish) || !assurance.FreshAuth || !assurance.MFASatisfied {
		writeProblem(w, r, 403, "ADVERTISING_IMPORT_FORBIDDEN", "Fresh MFA and current advertising publication permission are required.")
		return
	}
	if !h.csrfAllowed(r, session.CSRFToken) {
		writeProblem(w, r, 403, "ADMIN_CSRF_INVALID", "Refresh the page and try again.")
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if len(key) < 8 || len(key) > 160 || r.URL.RawQuery != "" {
		h.advertisingError(w, r, advertising.ErrInvalid)
		return
	}
	defer r.Body.Close()
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	d.DisallowUnknownFields()
	var input advertising.ImportInput
	if d.Decode(&input) != nil || d.Decode(new(any)) != io.EOF {
		h.advertisingError(w, r, advertising.ErrInvalid)
		return
	}
	result, replay, e := h.advertising.ImportReport(r.Context(), advertising.ImportAuthorization{TenantID: session.Principal.TenantID, Country: session.Principal.SelectedCountry, CommandID: key, RequestedBy: session.Principal.SubjectID}, input)
	if e != nil {
		h.advertisingError(w, r, e)
		return
	}
	if replay {
		w.Header().Set("Idempotency-Replayed", "true")
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, result)
}
func (h *Handler) advertisingScenario(w http.ResponseWriter, r *http.Request) {
	_, _, ok := h.authorize(w, r, adminops.CapabilityPolicy)
	if !ok {
		return
	}
	q := r.URL.Query()
	allowed := map[string]bool{"impressions": true, "ad_events": true, "ctr_basis_points": true, "ecpm_micros": true, "cpc_micros": true, "currency": true}
	for k, v := range q {
		if !allowed[k] || len(v) != 1 {
			h.advertisingError(w, r, advertising.ErrInvalid)
			return
		}
	}
	parse := func(k string) (int64, error) { return strconv.ParseInt(q.Get(k), 10, 64) }
	impressions, e1 := parse("impressions")
	events, e2 := parse("ad_events")
	ctr, e3 := parse("ctr_basis_points")
	ecpm, e4 := parse("ecpm_micros")
	cpc, e5 := parse("cpc_micros")
	if e1 != nil || e2 != nil || e3 != nil || e4 != nil || e5 != nil {
		h.advertisingError(w, r, advertising.ErrInvalid)
		return
	}
	result, e := advertising.Project(advertising.ScenarioInput{Impressions: impressions, AdEvents: events, CTRBasisPoints: ctr, ECPMMicros: ecpm, CPCMicros: cpc, Currency: q.Get("currency")})
	if e != nil {
		h.advertisingError(w, r, e)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, result)
}
func (h *Handler) advertisingError(w http.ResponseWriter, r *http.Request, e error) {
	status, code, message := 503, "ADVERTISING_UNAVAILABLE", "Advertising settings or reports could not be verified. Try again."
	switch {
	case errors.Is(e, advertising.ErrPending):
		w.Header().Set("Retry-After", "2")
		code, message = "ADVERTISING_IMPORT_PENDING", "The import is still being checked. Retry with the same request."
	case errors.Is(e, advertising.ErrProviderUnavailable), errors.Is(e, advertising.ErrUnavailable):
	case errors.Is(e, advertising.ErrForbidden):
		status, code, message = 403, "ADVERTISING_FORBIDDEN", "This action is not allowed."
	case errors.Is(e, advertising.ErrConflict):
		status, code, message = 409, "ADVERTISING_CONTEXT_CHANGED", "Settings changed. Refresh the policy before creating a new request."
	case errors.Is(e, advertising.ErrNotFound):
		status, code, message = 404, "ADVERTISING_NOT_FOUND", "The policy was not found for the selected country."
	case errors.Is(e, advertising.ErrInvalid):
		status, code, message = 422, "ADVERTISING_REQUEST_INVALID", "Check the advertising request details."
	}
	writeProblem(w, r, status, code, message)
}
