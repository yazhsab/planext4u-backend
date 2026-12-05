package adminshell

import (
	"context"
	"errors"
	"net/http"

	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/commercialgeo"
)

type CommercialGeographyReader interface {
	Workspace(context.Context, string, string) (commercialgeo.Workspace, error)
	LookupVendorSource(context.Context, string, string, string) (commercialgeo.VendorSource, error)
	LookupDeliverySource(context.Context, string, string, string) (commercialgeo.DeliverySource, error)
}

func (h *Handler) commercialGeoSource(w http.ResponseWriter, r *http.Request) {
	session, _, ok := h.authorize(w, r, adminops.CapabilityCountry)
	if !ok {
		return
	}
	var value any
	var err error
	if vendor := r.PathValue("vendor_id"); vendor != "" {
		value, err = h.commercialGeography.LookupVendorSource(r.Context(), session.Principal.TenantID, session.Principal.SelectedCountry, vendor)
	} else {
		value, err = h.commercialGeography.LookupDeliverySource(r.Context(), session.Principal.TenantID, session.Principal.SelectedCountry, r.PathValue("address_id"))
	}
	if err != nil {
		switch {
		case errors.Is(err, commercialgeo.ErrInvalid):
			writeProblem(w, r, http.StatusUnprocessableEntity, "GEOGRAPHIC_SOURCE_INVALID", "Enter a valid source reference.")
		case errors.Is(err, commercialgeo.ErrIncomplete), errors.Is(err, commercialgeo.ErrForbidden):
			writeProblem(w, r, http.StatusNotFound, "GEOGRAPHIC_SOURCE_UNAVAILABLE", "An eligible source was not found in this country.")
		default:
			writeProblem(w, r, http.StatusServiceUnavailable, "GEOGRAPHIC_SOURCE_UNAVAILABLE", "Source details could not be verified. Try again.")
		}
		return
	}
	writeJSON(w, http.StatusOK, value)
}

func (h *Handler) commercialGeoWorkspace(w http.ResponseWriter, r *http.Request) {
	session, _, ok := h.authorize(w, r, adminops.CapabilityCountry)
	if !ok {
		return
	}
	view, err := h.commercialGeography.Workspace(r.Context(), session.Principal.TenantID, session.Principal.SelectedCountry)
	if err != nil {
		writeProblem(w, r, http.StatusServiceUnavailable, "COMMERCIAL_GEOGRAPHY_UNAVAILABLE", "Verified service areas could not be loaded. Try again.")
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (h *Handler) organizationWorkspace(w http.ResponseWriter, r *http.Request) {
	session, _, ok := h.authorize(w, r, adminops.CapabilityCountry)
	if !ok {
		return
	}
	workspace, err := h.organizationService.Workspace(r.Context(), session.Principal.TenantID, session.Principal.SelectedCountry)
	if err != nil {
		writeProblem(w, r, http.StatusServiceUnavailable, "ORGANIZATION_UNAVAILABLE", "Organization details could not be loaded. Try again.")
		return
	}
	writeJSON(w, http.StatusOK, workspace)
}
