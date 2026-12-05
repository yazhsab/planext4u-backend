package adminshell

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/promotions"
)

type PromotionsReader interface {
	List(context.Context, promotions.Scope, string, int) (promotions.Page, error)
	Get(context.Context, promotions.Scope, string) (promotions.Campaign, error)
}

func (h *Handler) getPromotion(w http.ResponseWriter, r *http.Request) {
	session, _, ok := h.authorize(w, r, adminops.CapabilityCampaign)
	if !ok {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if len(r.URL.Query()) != 0 {
		writeProblem(w, r, 422, "PROMOTION_QUERY_INVALID", "Read this campaign using its selected identifier.")
		return
	}
	if !h.promotionsEnabled {
		writeProblem(w, r, 404, "PROMOTION_NOT_FOUND", "This governed campaign is unavailable in the selected country.")
		return
	}
	v, err := h.promotions.Get(r.Context(), promotions.Scope{TenantID: session.Principal.TenantID, Country: session.Principal.SelectedCountry}, r.PathValue("promotion_id"))
	switch {
	case errors.Is(err, promotions.ErrNotFound):
		writeProblem(w, r, 404, "PROMOTION_NOT_FOUND", "This campaign is unavailable in the selected country.")
	case errors.Is(err, promotions.ErrInvalid):
		writeProblem(w, r, 422, "PROMOTION_ID_INVALID", "Use a valid campaign identifier.")
	case err != nil:
		writeProblem(w, r, 503, "PROMOTIONS_UNAVAILABLE", "The campaign could not be verified. Try again.")
	default:
		writeJSON(w, http.StatusOK, v)
	}
}

type PromotionWorkspace struct {
	Enabled    bool                  `json:"enabled"`
	Items      []promotions.Campaign `json:"items"`
	NextCursor string                `json:"next_cursor,omitempty"`
}

func (h *Handler) promotionWorkspace(w http.ResponseWriter, r *http.Request) {
	session, _, ok := h.authorize(w, r, adminops.CapabilityCampaign)
	if !ok {
		return
	}
	query := r.URL.Query()
	for key, values := range query {
		if (key != "after" && key != "limit") || len(values) != 1 {
			writeProblem(w, r, 422, "PROMOTION_QUERY_INVALID", "Use a valid page cursor and limit for the selected country.")
			return
		}
	}
	limit := 50
	var e error
	if query.Get("limit") != "" {
		limit, e = strconv.Atoi(query.Get("limit"))
	}
	if e != nil || limit < 1 || limit > 100 {
		writeProblem(w, r, 422, "PROMOTION_QUERY_INVALID", "Use a page limit between 1 and 100.")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if !h.promotionsEnabled {
		writeJSON(w, http.StatusOK, PromotionWorkspace{Enabled: false, Items: []promotions.Campaign{}})
		return
	}
	page, e := h.promotions.List(r.Context(), promotions.Scope{TenantID: session.Principal.TenantID, Country: session.Principal.SelectedCountry}, query.Get("after"), limit)
	if e != nil {
		writeProblem(w, r, 503, "PROMOTIONS_UNAVAILABLE", "Campaign publication records could not be verified. Try again.")
		return
	}
	writeJSON(w, http.StatusOK, PromotionWorkspace{Enabled: h.promotionsEnabled, Items: page.Items, NextCursor: page.NextCursor})
}
