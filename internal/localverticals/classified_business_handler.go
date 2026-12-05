package localverticals

import (
	"context"
	"net/http"

	"github.com/yazhsab/planext4u-backend/internal/commercialgeo"
	"github.com/yazhsab/planext4u-backend/internal/media"
)

type classifiedDiscoveryReader interface {
	ClassifiedAt(Actor, string, string) (ClassifiedListing, error)
	RevealContactAt(Actor, string, ContactRequest, string) (ClassifiedListing, error)
}
type classifiedDiscoveryMediaReader interface {
	ResolveClassifiedMediaAt(Actor, string, string, string) (media.PrivatePresentation, error)
}
type classifiedDiscoveryReporter interface {
	ReportClassifiedAt(Actor, string, string, ReportRequest, string) (ClassifiedListing, bool, error)
}
type classifiedViewerProvider interface {
	ClassifiedViewerLocations(context.Context, Actor, string, int) (commercialgeo.DiscoveryViewerPage, error)
}

func (h *Handler) classifiedViewerLocations(w http.ResponseWriter, r *http.Request) {
	actor, ok := actorFrom(w, r)
	if !ok {
		return
	}
	provider, ok := h.service.(classifiedViewerProvider)
	if !ok {
		h.problem(w, r, ErrGeographyUnavailable)
		return
	}
	limit, err := parseLimit(r.URL.Query().Get("limit"))
	if err != nil {
		h.problem(w, r, ErrInvalidRequest)
		return
	}
	if limit == 0 {
		limit = 20
	}
	page, err := provider.ClassifiedViewerLocations(r.Context(), actor, r.URL.Query().Get("cursor"), limit)
	if err != nil {
		h.problem(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, page)
}
