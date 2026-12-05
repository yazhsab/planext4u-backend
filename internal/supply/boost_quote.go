package supply

import (
	"context"
	"fmt"
	"regexp"
	"time"

	"github.com/google/uuid"
)

const maxBoostQuoteRevision = 9007199254740991

var boostPlacementCode = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)

type BoostPlacementTerms struct {
	RateID       string    `json:"rate_id"`
	RateRevision int64     `json:"rate_revision"`
	Price        Money     `json:"price"`
	StartsAt     time.Time `json:"starts_at"`
	EndsAt       time.Time `json:"ends_at"`
	ValidUntil   time.Time `json:"valid_until"`
}

type BoostPlacementQuote struct {
	PromotionID       string               `json:"promotion_id"`
	PromotionRevision int64                `json:"promotion_revision"`
	PlacementCode     string               `json:"placement_code"`
	Available         bool                 `json:"available"`
	Terms             *BoostPlacementTerms `json:"terms,omitempty"`
}

func validBoostQuoteRevision(revision int64) bool {
	return revision > 0 && revision <= maxBoostQuoteRevision
}

func validBoostQuoteID(value string) bool {
	id, err := uuid.Parse(value)
	return err == nil && id != uuid.Nil && id.String() == value
}

// QuoteBoostPlacement reads explicit owner terms for one approved proposal.
// The quote is informational and carries no authority to reserve or spend.
func (service *PostgresService) QuoteBoostPlacement(ctx context.Context, actor Actor, id string, revision int64, placement string) (BoostPlacementQuote, error) {
	if !validBoostQuoteID(id) || !validBoostQuoteRevision(revision) || !boostPlacementCode.MatchString(placement) {
		return BoostPlacementQuote{}, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, supplyOperationTimeout)
	defer cancel()
	tx, err := service.beginPromotionRead(ctx, actor)
	if err != nil {
		return BoostPlacementQuote{}, err
	}
	defer tx.Rollback(ctx)

	var state string
	var rateID, currency *string
	var rateRevision, price *int64
	var starts, ends, validUntil *time.Time
	err = tx.QueryRow(ctx, `SELECT result,rate_id::text,rate_revision,price_minor,currency,starts_at,ends_at,valid_until
		FROM supply.quote_vendor_boost_placement($1,$2,$3,$4,$5,$6)`, actor.TenantID, actor.Country,
		actor.Subject, id, revision, placement).Scan(&state, &rateID, &rateRevision, &price, &currency, &starts, &ends, &validUntil)
	if err != nil {
		return BoostPlacementQuote{}, fmt.Errorf("%w: %v", ErrPromotionAuthorityUnavailable, err)
	}
	quote := BoostPlacementQuote{PromotionID: id, PromotionRevision: revision, PlacementCode: placement}
	switch state {
	case "AVAILABLE":
		if rateID == nil || rateRevision == nil || price == nil || currency == nil ||
			starts == nil || ends == nil || validUntil == nil {
			return BoostPlacementQuote{}, ErrPromotionAuthorityUnavailable
		}
		quote.Available = true
		quote.Terms = &BoostPlacementTerms{
			RateID: *rateID, RateRevision: *rateRevision, Price: Money{AmountMinor: *price, Currency: *currency},
			StartsAt: starts.UTC(), EndsAt: ends.UTC(), ValidUntil: validUntil.UTC(),
		}
	case "UNAVAILABLE":
	case "INVALID":
		return BoostPlacementQuote{}, ErrInvalidRequest
	case "FORBIDDEN":
		return BoostPlacementQuote{}, ErrForbidden
	case "NOT_FOUND":
		return BoostPlacementQuote{}, ErrNotFound
	case "STALE":
		return BoostPlacementQuote{}, ErrConflict
	case "UNREVIEWED":
		return BoostPlacementQuote{}, ErrInvalidTransition
	default:
		return BoostPlacementQuote{}, ErrPromotionAuthorityUnavailable
	}
	if err = requirePromotionActivity(ctx, tx, actor); err != nil {
		return BoostPlacementQuote{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return BoostPlacementQuote{}, fmt.Errorf("%w: %v", ErrPromotionAuthorityUnavailable, err)
	}
	return quote, nil
}
