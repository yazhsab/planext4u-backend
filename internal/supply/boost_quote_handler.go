package supply

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
)

func (handler *Handler) quoteBoostPlacement(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	actor, ok := supplyActor(w, r)
	if !ok {
		return
	}
	workflow, ok := handler.service.(interface {
		QuoteBoostPlacement(context.Context, Actor, string, int64, string) (BoostPlacementQuote, error)
	})
	if !ok {
		handler.problem(w, r, ErrPromotionAuthorityUnavailable)
		return
	}

	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(query) != 2 || len(query["revision"]) != 1 || len(query["placement_code"]) != 1 {
		handler.problem(w, r, ErrInvalidRequest)
		return
	}
	rawRevision := query.Get("revision")
	revision, err := strconv.ParseInt(rawRevision, 10, 64)
	if err != nil || !validBoostQuoteRevision(revision) || strconv.FormatInt(revision, 10) != rawRevision ||
		!boostPlacementCode.MatchString(query.Get("placement_code")) {
		handler.problem(w, r, ErrInvalidRequest)
		return
	}
	quote, err := workflow.QuoteBoostPlacement(r.Context(), actor, r.PathValue("promotion_id"), revision, query.Get("placement_code"))
	if err != nil {
		handler.problem(w, r, err)
		return
	}
	writeSupplyJSON(w, http.StatusOK, quote)
}
