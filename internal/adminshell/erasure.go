package adminshell

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/erasureassessment"
	"github.com/yazhsab/planext4u-backend/internal/erasurepolicy"
)

type ErasureReadAuthorizer interface {
	AuthorizeErasureRead(context.Context, pgx.Tx, adminops.Principal, string, bool) error
}

type countryErasureStatusAuthorizer interface {
	AuthorizeCountryErasureStatus(context.Context, pgx.Tx, adminops.Principal) error
}

func (h *Handler) privateMediaErasureStatus(w http.ResponseWriter, r *http.Request) {
	h.countryErasureStatus(w, r, h.erasureRegistry.PrivateMediaErasureStatus)
}

func (h *Handler) unusedDeliverySignatureErasureStatus(w http.ResponseWriter, r *http.Request) {
	h.countryErasureStatus(w, r, h.erasureRegistry.UnusedDeliverySignatureErasureStatus)
}

func (h *Handler) unusedDeliveryPhotoTombstoneStatus(w http.ResponseWriter, r *http.Request) {
	h.countryErasureStatus(w, r, h.erasureRegistry.UnusedDeliveryPhotoTombstoneStatus)
}

func (h *Handler) boundDeliveryPhotoErasureStatus(w http.ResponseWriter, r *http.Request) {
	h.countryErasureStatus(w, r, h.erasureRegistry.BoundDeliveryPhotoErasureStatus)
}

func (h *Handler) boundDeliverySignatureErasureStatus(w http.ResponseWriter, r *http.Request) {
	h.countryErasureStatus(w, r, h.erasureRegistry.BoundDeliverySignatureErasureStatus)
}

func (h *Handler) boundDeliverySignatureRestoreRecoveryStatus(w http.ResponseWriter, r *http.Request) {
	h.countryErasureStatus(w, r, h.erasureRegistry.BoundDeliverySignatureRestoreRecoveryStatus)
}

func (h *Handler) boundDeliveryPhotoRestoreRecoveryStatus(w http.ResponseWriter, r *http.Request) {
	h.countryErasureStatus(w, r, h.erasureRegistry.BoundDeliveryPhotoRestoreRecoveryStatus)
}

func (h *Handler) savedAddressErasureStatus(w http.ResponseWriter, r *http.Request) {
	h.countryErasureStatus(w, r, h.erasureRegistry.SavedAddressErasureStatus)
}

func (h *Handler) countryErasureStatus(w http.ResponseWriter, r *http.Request, read func(context.Context, erasurepolicy.Scope, string, erasurepolicy.Guard) (string, error)) {
	w.Header().Set("Cache-Control", "no-store")
	session, capabilities, ok := h.authorize(w, r, adminops.CapabilityPolicy)
	if !ok {
		return
	}
	if r.URL.RawQuery != "" {
		h.erasureError(w, r, erasurepolicy.ErrInvalid)
		return
	}
	authority, ok := h.erasureRead.(countryErasureStatusAuthorizer)
	if !ok {
		h.erasureError(w, r, erasurepolicy.ErrForbidden)
		return
	}
	principal := operationPrincipal(session.Principal, capabilities)
	scope := erasurepolicy.Scope{TenantID: principal.TenantID, IssuingCountry: principal.Country}
	status, err := read(r.Context(), scope, r.PathValue("change_id"), func(ctx context.Context, tx pgx.Tx) error {
		return authority.AuthorizeCountryErasureStatus(ctx, tx, principal)
	})
	if err != nil {
		h.erasureError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": status})
}

type identitySourceAssessment struct {
	State string                    `json:"state"`
	Facts *erasureassessment.Result `json:"facts,omitempty"`
}

type mediaSourceAssessment struct {
	State string                         `json:"state"`
	Facts *erasureassessment.MediaResult `json:"facts,omitempty"`
}

type erasurePreviewResponse struct {
	erasurepolicy.Preview
	Identity *identitySourceAssessment `json:"identity_source_assessment,omitempty"`
	Media    *mediaSourceAssessment    `json:"media_source_assessment,omitempty"`
}

func (h *Handler) erasureWorkspace(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	session, capabilities, ok := h.authorize(w, r, adminops.CapabilityPolicy)
	if !ok {
		return
	}
	p := operationPrincipal(session.Principal, capabilities)
	jurisdiction := p.Country
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		h.erasureError(w, r, erasurepolicy.ErrInvalid)
		return
	}
	if len(query) != 0 {
		if len(query) != 1 || len(query["jurisdiction"]) != 1 || query.Get("jurisdiction") == "" {
			h.erasureError(w, r, erasurepolicy.ErrInvalid)
			return
		}
		jurisdiction = query.Get("jurisdiction")
	}
	result, err := h.erasureRegistry.Workspace(r.Context(), erasurepolicy.Scope{TenantID: p.TenantID, IssuingCountry: p.Country}, jurisdiction,
		func(ctx context.Context, tx pgx.Tx) error {
			return h.erasureRead.AuthorizeErasureRead(ctx, tx, p, jurisdiction, false)
		})
	if err != nil {
		h.erasureError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) erasurePreview(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	session, capabilities, ok := h.authorize(w, r, adminops.CapabilityPolicy)
	if !ok {
		return
	}
	if !h.csrfAllowed(r, session.CSRFToken) {
		writeProblem(w, r, http.StatusForbidden, "ADMIN_CSRF_FORBIDDEN", "Refresh the administrator session and try again.")
		return
	}
	var input struct {
		Jurisdiction string `json:"jurisdiction"`
		SubjectID    string `json:"subject_id"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 2048)
	defer r.Body.Close()
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if r.URL.RawQuery != "" || decoder.Decode(&input) != nil || !errors.Is(decoder.Decode(new(any)), io.EOF) {
		h.erasureError(w, r, erasurepolicy.ErrInvalid)
		return
	}
	preview := func(principal adminops.Principal) (erasurepolicy.Preview, error) {
		scope := erasurepolicy.Scope{TenantID: principal.TenantID, IssuingCountry: principal.Country}
		return h.erasureRegistry.Preview(r.Context(), scope, input.Jurisdiction, input.SubjectID, func(ctx context.Context, tx pgx.Tx) error {
			return h.erasureRead.AuthorizeErasureRead(ctx, tx, principal, input.Jurisdiction, true)
		})
	}
	result, err := preview(operationPrincipal(session.Principal, capabilities))
	if err != nil {
		h.erasureError(w, r, err)
		return
	}
	checkMedia := h.mediaErasureAssessment != nil && input.Jurisdiction != erasureassessment.Global
	if h.identityErasureAssessment == nil && !checkMedia {
		writeJSON(w, http.StatusOK, result)
		return
	}

	// The registry transaction has closed. Read from the owner without holding
	// admin policy locks, then verify the live administrator before disclosure.
	scope := erasureassessment.Scope{
		TenantID: session.Principal.TenantID, SubjectID: input.SubjectID, Jurisdiction: input.Jurisdiction,
	}
	sourceCtx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	var observed erasurePreviewResponse
	var sources sync.WaitGroup
	if h.identityErasureAssessment != nil {
		sources.Go(func() {
			facts, sourceErr := h.identityErasureAssessment.Assess(sourceCtx, scope)
			observation := &identitySourceAssessment{State: "UNAVAILABLE"}
			switch {
			case errors.Is(sourceErr, erasureassessment.ErrNotFound) && scope.Jurisdiction == erasureassessment.Global:
				observation.State = "NOT_FOUND"
			case sourceErr == nil && facts.ValidFor(scope.Jurisdiction):
				observation.State, observation.Facts = "OBSERVED", &facts
			}
			observed.Identity = observation
		})
	}
	if checkMedia {
		sources.Go(func() {
			facts, sourceErr := h.mediaErasureAssessment.AssessMedia(sourceCtx, scope)
			observation := &mediaSourceAssessment{State: "UNAVAILABLE"}
			if sourceErr == nil && facts.ValidFor(scope.Jurisdiction) {
				observation.State, observation.Facts = "OBSERVED", &facts
			}
			observed.Media = observation
		})
	}
	sources.Wait()
	current, capabilities, ok := h.authorize(w, r, adminops.CapabilityPolicy)
	if !ok {
		return
	}
	before, after := session.Principal, current.Principal
	if before.SessionID != after.SessionID || before.TenantID != after.TenantID || before.SubjectID != after.SubjectID ||
		before.SelectedCountry != after.SelectedCountry || !h.csrfAllowed(r, current.CSRFToken) {
		h.erasureError(w, r, adminops.ErrForbidden)
		return
	}
	result, err = preview(operationPrincipal(current.Principal, capabilities))
	if err != nil {
		h.erasureError(w, r, err)
		return
	}
	if (observed.Identity != nil && observed.Identity.Facts != nil) || (observed.Media != nil && observed.Media.Facts != nil) {
		result.SourceFacts = "PARTIAL"
	}
	observed.Preview = result
	writeJSON(w, http.StatusOK, observed)
}

func (h *Handler) erasureError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, erasurepolicy.ErrJobNotFound):
		writeProblem(w, r, 404, "MEDIA_ERASURE_JOB_NOT_FOUND", "The private media erasure job was not found in this country.")
	case errors.Is(err, erasurepolicy.ErrReceiptNotFound):
		writeProblem(w, r, 404, "SAVED_ADDRESS_ERASURE_RECEIPT_NOT_FOUND", "The saved address erasure receipt was not found in this country.")
	case errors.Is(err, erasurepolicy.ErrInvalid):
		writeProblem(w, r, 422, "ERASURE_REQUEST_INVALID", "Check the selected jurisdiction and account identifier.")
	case errors.Is(err, adminops.ErrFreshMFARequired):
		writeProblem(w, r, 403, "ADMIN_FRESH_MFA_REQUIRED", "Re-authenticate with multi-factor authentication to preview this account.")
	case errors.Is(err, adminops.ErrForbidden), errors.Is(err, erasurepolicy.ErrForbidden):
		writeProblem(w, r, 403, "ERASURE_SCOPE_FORBIDDEN", "This administrator cannot access the requested erasure policy jurisdiction.")
	default:
		writeProblem(w, r, 503, "ERASURE_REGISTRY_UNAVAILABLE", "The policy and hold registry could not be verified. Try again.")
	}
}
