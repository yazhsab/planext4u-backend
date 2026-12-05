package checkout

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/yazhsab/planext4u-backend/internal/commerce"
	"github.com/yazhsab/planext4u-backend/internal/promotions"
)

type PromotionAuthority interface {
	ReaderReady(context.Context) error
	Published(context.Context, promotions.Scope, string) (promotions.Authority, error)
	ValidateInTransaction(context.Context, pgx.Tx, promotions.Scope, promotions.Authority) error
}

func (p *PostgresConfigurationProvider) legacyPromotionReady(ctx context.Context) error {
	authority, err := promotions.NewService(p.pool, time.Now)
	if err != nil {
		return err
	}
	return authority.LegacyReady(ctx)
}

func configurePromotions(store stateStore, authority PromotionAuthority) error {
	if authority == nil {
		return nil
	}
	setter, ok := store.(interface{ setPromotions(PromotionAuthority) })
	if !ok {
		return ErrPromotionInvalid
	}
	setter.setPromotions(authority)
	return nil
}
func (s *PostgresStore) setPromotions(authority PromotionAuthority) { s.promotions = authority }
func (s *Service) promotion(ctx context.Context, scope Scope, configuration Configuration, code, currency string) (Promotion, *promotions.Authority, error) {
	if s.deps.Promotions == nil {
		v, found := checkoutPromotion(configuration, scope.Country, code)
		if !found {
			return Promotion{}, nil, ErrPromotionInvalid
		}
		return v, nil, nil
	}
	a, e := s.deps.Promotions.Published(ctx, promotions.Scope{TenantID: scope.TenantID, Country: scope.Country}, code)
	if errors.Is(e, promotions.ErrInactive) || errors.Is(e, promotions.ErrConflict) || errors.Is(e, promotions.ErrInvalid) {
		return Promotion{}, nil, ErrPromotionInvalid
	}
	if e != nil {
		return Promotion{}, nil, e
	}
	if a.Terms.Code != code || a.Terms.Currency != currency {
		return Promotion{}, nil, ErrPromotionInvalid
	}
	t := a.Terms
	return Promotion{Code: t.Code, Country: scope.Country, MinimumSubtotal: t.MinimumSubtotalMinor, DiscountBasisPts: t.DiscountBasisPoints, MaximumDiscount: t.MaximumDiscountMinor, StartsAt: t.StartsAt, EndsAt: t.EndsAt}, &a, nil
}
func (s *PostgresStore) validatePromotionAuthorization(ctx context.Context, tx pgx.Tx, value placeIntent) error {
	q := value.Quote
	if s.promotions == nil {
		if q.PromotionAuthority != nil {
			return ErrPromotionInvalid
		}
		if q.PromotionCode != "" {
			if err := promotions.LegacyAllowedInTransaction(ctx, tx, promotions.Scope{TenantID: value.Scope.TenantID, Country: value.Scope.Country}); errors.Is(err, promotions.ErrInactive) {
				return ErrPromotionInvalid
			} else {
				return err
			}
		}
		return nil
	}
	if q.PromotionCode == "" {
		if q.PromotionAuthority != nil {
			return ErrPromotionInvalid
		}
		return nil
	}
	if q.PromotionAuthority == nil || q.PromotionAuthority.Terms.Code != q.PromotionCode || q.PromotionAuthority.Terms.Currency != q.Subtotal.Currency {
		return ErrPromotionInvalid
	}
	if !promotionPayables(q.Items, q.LineCommercialTerms, q.Discount.AmountMinor, q.Subtotal.Currency) {
		return ErrPromotionInvalid
	}
	a := *q.PromotionAuthority
	discount, e := promotions.Discount(promotions.Scope{TenantID: value.Scope.TenantID, Country: value.Scope.Country}, a.Terms, q.Subtotal.AmountMinor)
	if e != nil || discount != q.Discount.AmountMinor || q.Discount.Currency != a.Terms.Currency {
		return ErrPromotionInvalid
	}
	e = s.promotions.ValidateInTransaction(ctx, tx, promotions.Scope{TenantID: value.Scope.TenantID, Country: value.Scope.Country}, a)
	if errors.Is(e, promotions.ErrInactive) || errors.Is(e, promotions.ErrConflict) || errors.Is(e, promotions.ErrInvalid) {
		return ErrPromotionInvalid
	}
	return e
}

// A discount does not authorize negative supplier earnings or a guessed
// platform subsidy. Use the exact original allocation and vendor commission.
func promotionPayables(items []commerce.CartLine, terms []LineCommercialTerms, discount int64, currency string) bool {
	if len(items) == 0 || len(items) != len(terms) {
		return false
	}
	discounts, err := allocate(items, discount)
	if err != nil {
		return false
	}
	type payable struct{ gross, commission int64 }
	amounts := map[string]payable{}
	for i, line := range items {
		t := terms[i]
		if line.VendorID != t.VendorID || line.VariantID != t.VariantID || line.ItemID != t.ItemID || line.LineTotal.Currency != currency || t.Commission.Currency != currency || t.Commission.AmountMinor < 0 {
			return false
		}
		v := amounts[line.VendorID]
		v.gross, err = addAmounts(v.gross, line.LineTotal.AmountMinor-discounts[i])
		if err != nil {
			return false
		}
		v.commission, err = addAmounts(v.commission, t.Commission.AmountMinor)
		if err != nil {
			return false
		}
		amounts[line.VendorID] = v
	}
	for _, v := range amounts {
		if v.gross <= 0 || v.commission > v.gross {
			return false
		}
	}
	return true
}

func promotionFenceRefused(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "23514" && pg.ConstraintName == "promotion_authorization_current"
}

func (s *PostgresStore) checkPromotionQuote(ctx context.Context, value placeIntent) error {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	return s.validatePromotionAuthorization(ctx, tx, value)
}

// Refusal serializes with the ORIGINAL first request using its exact command
// lock. Any already-authorized intent wins, including an unknown payment. Only
// the absence of that durable authority permits this zero-effect tombstone.
func (s *PostgresStore) rejectPromotionCommand(ctx context.Context, value placeIntent) (placeIntent, bool, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return placeIntent{}, false, err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "checkout-place:"+value.Scope.TenantID+":"+value.Scope.Country+":"+value.Scope.CustomerID+":"+value.Key); err != nil {
		return placeIntent{}, false, err
	}
	prior, found, err := scanPlaceIntent(tx.QueryRow(ctx, `SELECT authorized_terms,progress,state,COALESCE(lease_token::text,''),attempts,request_fingerprint FROM commerce.checkout_place_intents WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3 AND idempotency_key=$4`, value.Scope.TenantID, value.Scope.Country, value.Scope.CustomerID, value.Key), value.Fingerprint)
	if err != nil {
		return placeIntent{}, false, err
	}
	if found {
		return prior, true, tx.Commit(ctx)
	}
	value.Progress = placeProgress{}
	value.State, value.Token, value.Attempts = "", "", 0
	payload, err := json.Marshal(value)
	if err != nil {
		return placeIntent{}, false, err
	}
	return s.refusePromotionIntent(ctx, tx, value, payload, s.clock().UTC())
}

func (s *PostgresStore) refusePromotionIntent(ctx context.Context, tx pgx.Tx, value placeIntent, payload []byte, now time.Time) (placeIntent, bool, error) {
	result, err := tx.Exec(ctx, `INSERT INTO commerce.checkout_place_intents(id,tenant_id,country,customer_identity_id,idempotency_key,request_fingerprint,authorized_terms,state,next_attempt_at,created_at,updated_at) VALUES($1,$2,$3,$4,$5,$6,$7,'CANCELLED',NULL,$8,$8) ON CONFLICT(tenant_id,country,customer_identity_id,idempotency_key) DO NOTHING`, value.ID, value.Scope.TenantID, value.Scope.Country, value.Scope.CustomerID, value.Key, checkoutFingerprint(value.Fingerprint), payload, now)
	if err != nil {
		return placeIntent{}, false, err
	}
	if err = tx.Commit(ctx); err != nil {
		return placeIntent{}, false, err
	}
	saved, found, err := s.loadPlaceIntent(ctx, value.Scope, value.Key, value.Fingerprint)
	if err == nil && !found {
		err = ErrPlacementPending
	}
	return saved, result.RowsAffected() == 0, err
}
func promotionQuoteFingerprint(q Quote) string {
	if q.PromotionAuthority == nil {
		return ""
	}
	raw, _ := json.Marshal(q.PromotionAuthority)
	return "\x00governed-promotion:" + string(raw)
}
