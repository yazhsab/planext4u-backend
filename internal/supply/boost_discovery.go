package supply

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
)

const boostPlacementPageSize = 20

type BoostPlacementPage struct {
	PromotionID       string   `json:"promotion_id"`
	PromotionRevision int64    `json:"promotion_revision"`
	Placements        []string `json:"placements"`
	NextCursor        *string  `json:"next_cursor,omitempty"`
}

// DiscoverBoostPlacements returns eligible codes for the exact approved proposal.
// A subsequent quote checks the current terms again when a code is selected.
func (service *PostgresService) DiscoverBoostPlacements(ctx context.Context, actor Actor, id string, revision int64, after string) (BoostPlacementPage, error) {
	if !validBoostQuoteID(id) || !validBoostQuoteRevision(revision) || (after != "" && !boostPlacementCode.MatchString(after)) {
		return BoostPlacementPage{}, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, supplyOperationTimeout)
	defer cancel()
	tx, err := service.beginPromotionRead(ctx, actor)
	if err != nil {
		return BoostPlacementPage{}, err
	}
	defer tx.Rollback(ctx)

	page := BoostPlacementPage{PromotionID: id, PromotionRevision: revision}
	var result string
	if err := tx.QueryRow(ctx, `SELECT result,placement_codes,next_cursor FROM supply.discover_vendor_boost_placements($1,$2,$3,$4,$5,$6)`,
		actor.TenantID, actor.Country, actor.Subject, id, revision, after).Scan(&result, &page.Placements, &page.NextCursor); err != nil {
		return BoostPlacementPage{}, fmt.Errorf("%w: %v", ErrPromotionAuthorityUnavailable, err)
	}
	switch result {
	case "OK":
	case "INVALID":
		return BoostPlacementPage{}, ErrInvalidRequest
	case "FORBIDDEN":
		return BoostPlacementPage{}, ErrForbidden
	case "NOT_FOUND":
		return BoostPlacementPage{}, ErrNotFound
	case "STALE":
		return BoostPlacementPage{}, ErrConflict
	case "UNREVIEWED":
		return BoostPlacementPage{}, ErrInvalidTransition
	default:
		return BoostPlacementPage{}, ErrPromotionAuthorityUnavailable
	}
	if page.Placements == nil || len(page.Placements) > boostPlacementPageSize ||
		(page.NextCursor != nil && (len(page.Placements) != boostPlacementPageSize || *page.NextCursor != page.Placements[boostPlacementPageSize-1])) {
		return BoostPlacementPage{}, ErrPromotionAuthorityUnavailable
	}
	if err := requirePromotionActivity(ctx, tx, actor); err != nil {
		return BoostPlacementPage{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return BoostPlacementPage{}, fmt.Errorf("%w: %v", ErrPromotionAuthorityUnavailable, err)
	}
	return page, nil
}

func (handler *Handler) discoverBoostPlacements(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	actor, ok := supplyActor(w, r)
	if !ok {
		return
	}
	workflow, ok := handler.service.(interface {
		DiscoverBoostPlacements(context.Context, Actor, string, int64, string) (BoostPlacementPage, error)
	})
	if !ok {
		handler.problem(w, r, ErrPromotionAuthorityUnavailable)
		return
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(query["revision"]) != 1 {
		handler.problem(w, r, ErrInvalidRequest)
		return
	}
	after, hasAfter := query["after"]
	if (!hasAfter && len(query) != 1) || (hasAfter && (len(query) != 2 || len(after) != 1 || !boostPlacementCode.MatchString(after[0]))) {
		handler.problem(w, r, ErrInvalidRequest)
		return
	}
	rawRevision := query.Get("revision")
	revision, err := strconv.ParseInt(rawRevision, 10, 64)
	if err != nil || !validBoostQuoteRevision(revision) || strconv.FormatInt(revision, 10) != rawRevision {
		handler.problem(w, r, ErrInvalidRequest)
		return
	}
	page, err := workflow.DiscoverBoostPlacements(r.Context(), actor, r.PathValue("promotion_id"), revision, query.Get("after"))
	if err != nil {
		handler.problem(w, r, err)
		return
	}
	writeSupplyJSON(w, http.StatusOK, page)
}
