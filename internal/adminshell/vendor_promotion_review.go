package adminshell

import (
	"context"
	"net/http"

	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/supply"
)

type VendorPromotionReviewReader interface {
	ListPendingPromotionReviews(context.Context, string, string, string, int) (supply.PromotionPage, error)
}

func (h *Handler) vendorPromotionQueue(reader VendorPromotionReviewReader) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		session, _, ok := h.authorize(w, r, adminops.CapabilityCampaign)
		if !ok {
			return
		}
		after, limit, err := supply.ParsePromotionPage(r.URL.RawQuery)
		if err != nil {
			writeProblem(w, r, http.StatusUnprocessableEntity, "PROMOTION_REVIEW_QUERY_INVALID", "Use a valid review cursor and page size.")
			return
		}
		page, err := reader.ListPendingPromotionReviews(r.Context(), session.Principal.TenantID, session.Principal.SelectedCountry, after, limit)
		if err != nil {
			writeProblem(w, r, http.StatusServiceUnavailable, "PROMOTION_REVIEW_QUEUE_UNAVAILABLE", "Vendor promotion reviews could not be loaded. Try again.")
			return
		}
		writeJSON(w, http.StatusOK, page)
	}
}
