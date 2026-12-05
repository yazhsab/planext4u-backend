package food

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"
	pay "github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/purchasetender"
	"github.com/yazhsab/planext4u-backend/internal/supplierterms"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
	"github.com/yazhsab/planext4u-backend/internal/walletcash"
)

var ErrTenderChanged = errors.New("food tender changed; review the exact payment breakdown")

// SetMonetaryWallet enables new reviewed tender authorizations. Existing durable
// intents retain the originally purchased legacy terms during rollout/recovery.
func (s *PostgresService) SetMonetaryWallet(w purchasetender.MonetaryWallet) { s.cash = w }

func hasFoodTenderRequest(r CreateOrderRequest) bool {
	return r.WalletPoints != 0 || r.CashWalletMinor != 0 || r.CartRevision != 0 || r.TenderFingerprint != ""
}

func (s *PostgresService) foodTenderReady(ctx context.Context) error {
	return s.foodTenderReadyOn(ctx, s.pool)
}

// Reuse the owning transaction for Food reads: borrowing another connection
// while authorization holds one can exhaust even an otherwise healthy pool.
func (s *PostgresService) foodTenderReadyOn(ctx context.Context, q foodQuerier) error {
	if s.cash == nil || s.supplierTerms == nil {
		return pay.ErrProviderUnavailable
	}
	if err := s.cash.PurchaseAuthorizationReady(ctx); err != nil {
		return errors.Join(pay.ErrProviderUnavailable, err)
	}
	if s.wallet != nil {
		ready, ok := s.wallet.(interface{ PurchaseAuthorizationReady(context.Context) error })
		if !ok {
			return pay.ErrProviderUnavailable
		}
		if err := ready.PurchaseAuthorizationReady(ctx); err != nil {
			return errors.Join(pay.ErrProviderUnavailable, err)
		}
	}
	var ready bool
	if err := q.QueryRow(ctx, `SELECT to_regclass('food.reviewed_purchase_terms') IS NOT NULL`).Scan(&ready); err != nil {
		return err
	}
	if !ready {
		return pay.ErrProviderUnavailable
	}
	return nil
}

func (s *PostgresService) TenderQuote(actor Actor, cartID string, input purchasetender.QuoteRequest) (purchasetender.Quote, error) {
	if !postgresFoodActor(actor) || !hasRole(actor, "CUSTOMER") || !postgresFoodUUID(cartID) || input.WalletPoints < 0 || input.CashWalletMinor < 0 {
		return purchasetender.Quote{}, ErrInvalidRequest
	}
	if s.cash == nil || s.supplierTerms == nil {
		return purchasetender.Quote{}, pay.ErrProviderUnavailable
	}
	ctx, cancel := context.WithTimeout(context.Background(), foodOperationTimeout)
	defer cancel()
	if err := s.foodTenderReady(ctx); err != nil {
		return purchasetender.Quote{}, err
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return purchasetender.Quote{}, err
	}
	defer tx.Rollback(ctx)
	cart, err := loadCart(ctx, tx, cartID, true)
	if errors.Is(err, pgx.ErrNoRows) {
		return purchasetender.Quote{}, ErrNotFound
	}
	if err != nil {
		return purchasetender.Quote{}, err
	}
	if cart.CustomerID != actor.Subject || cart.tenantID != actor.TenantID || cart.country != actor.Country {
		return purchasetender.Quote{}, ErrForbidden
	}
	if !s.Now().Before(cart.ExpiresAt) {
		return purchasetender.Quote{}, ErrConflict
	}
	restaurant, err := loadRestaurant(ctx, tx, cart.Restaurant.ID, actor.TenantID, actor.Country, true)
	if err != nil {
		return purchasetender.Quote{}, err
	}
	if !restaurant.Verified || !restaurant.Open || !beforeCutoff(s.Now(), restaurant.AcceptUntilMinute) {
		return purchasetender.Quote{}, ErrRestaurantClosed
	}
	if err = s.authorizeParticipants(ctx, tx, actor.TenantID, actor.Country, actor.Subject, restaurant.OwnerID); err != nil {
		return purchasetender.Quote{}, err
	}
	policy, err := loadFoodPolicy(ctx, tx, actor.TenantID, actor.Country)
	if err != nil {
		return purchasetender.Quote{}, err
	}
	supplier, err := s.supplierTerms.AuthorizeInTransaction(ctx, tx, supplierterms.Request{TenantID: actor.TenantID, Country: actor.Country, CustomerID: actor.Subject, SourceKind: "FOOD", SourceID: cart.ID, PayeeID: restaurant.OwnerID, Currency: cart.Subtotal.Currency, GrossMinor: cart.Subtotal.AmountMinor})
	if err != nil {
		return purchasetender.Quote{}, err
	}
	method := purchasetender.ExternalMethod(cart.Total.Currency, cart.Total.AmountMinor, input.WalletPoints, policy.walletPointValueMinor, input.CashWalletMinor)
	plan, err := foodTenderPlan(cart, supplier, policy.walletPointValueMinor, input.WalletPoints, input.CashWalletMinor, method)
	if err != nil {
		return purchasetender.Quote{}, err
	}
	if input.CashWalletMinor > 0 {
		a, readErr := s.cash.Account(ctx, walletcash.Scope{TenantID: actor.TenantID, Country: actor.Country, CustomerID: actor.Subject})
		if readErr != nil {
			return purchasetender.Quote{}, readErr
		}
		if a.Currency != plan.Gross.Currency || a.RequiresReconciliation {
			return purchasetender.Quote{}, walletcash.ErrReview
		}
		if a.AvailableMinor < input.CashWalletMinor {
			return purchasetender.Quote{}, walletcash.ErrInsufficient
		}
	}
	if input.WalletPoints > 0 {
		reader, ok := s.wallet.(interface {
			Account(wallet.Scope) (wallet.Account, error)
		})
		if !ok {
			return purchasetender.Quote{}, pay.ErrProviderUnavailable
		}
		a, readErr := reader.Account(wallet.Scope{TenantID: actor.TenantID, Country: actor.Country, CustomerID: actor.Subject})
		if readErr != nil {
			return purchasetender.Quote{}, readErr
		}
		if a.Balance < input.WalletPoints {
			return purchasetender.Quote{}, wallet.ErrInsufficientBalance
		}
	}
	return foodTenderReview(cart, supplier, plan)
}

func foodTenderPlan(cart Cart, supplier supplierterms.Snapshot, pointValue, points, cash int64, method pay.Method) (purchasetender.Plan, error) {
	return purchasetender.New(purchasetender.Input{Gross: pay.Money{AmountMinor: cart.Total.AmountMinor, Currency: cart.Total.Currency}, CapBasisMinor: cart.Subtotal.AmountMinor, PointValueMinor: pointValue, WalletPoints: points, WalletRedemptionBasisPoints: supplier.WalletRedemptionBasisPoints, VendorTier: supplier.Tier, CashWalletMinor: cash, Method: method})
}

func foodTenderReview(cart Cart, supplier supplierterms.Snapshot, plan purchasetender.Plan) (purchasetender.Quote, error) {
	// The final order gets a different source UUID from its cart preview. All
	// commercial evidence stays bound; only that not-yet-assigned identity differs.
	supplier.SourceID, supplier.Fingerprint = "", ""
	return purchasetender.Review(plan, cart.Revision, cart.ExpiresAt, struct {
		Tenant, Country, Customer, CartID, RestaurantID, PricingVersion string
		Supplier                                                        supplierterms.Snapshot
	}{cart.tenantID, cart.country, cart.CustomerID, cart.ID, cart.Restaurant.ID, cart.PricingVersion, supplier})
}

func foodCashPurchase(t foodPlaceTerms) purchasetender.CashPurchase {
	return purchasetender.CashPurchase{Scope: walletcash.Scope{TenantID: t.TenantID, Country: t.Country, CustomerID: t.CustomerID}, Source: walletcash.Source{Kind: "FOOD", ID: t.ID}, Amount: t.Tender.CashWalletApplied, ExpiresAt: t.ExpiresAt, Key: foodPlaceKey(t, "cash")}
}

func foodExternalAmount(value Order) pay.Money {
	if value.tender != nil {
		return value.tender.ExternalDue
	}
	return pay.Money{AmountMinor: value.Total.AmountMinor, Currency: value.Total.Currency}
}

func applyFoodTender(value *Order, t foodPlaceTerms, progress foodPlaceProgress) error {
	if t.Tender == nil {
		return nil
	}
	if err := t.Tender.Validate(); err != nil || t.Tender.Gross != (pay.Money{AmountMinor: value.Total.AmountMinor, Currency: value.Total.Currency}) || t.Tender.PaymentMethod != pay.Method(value.Payment.Method) || t.WalletPoints != t.Tender.WalletPoints {
		return pay.ErrReconciliation
	}
	if progress.PaymentID != value.Payment.Reference || (t.Tender.WalletPoints > 0 && (progress.WalletDebitID == "" || progress.WalletDebitID != value.walletDebitID)) || (t.Tender.WalletPoints == 0 && (progress.WalletDebitID != "" || value.walletDebitID != "")) {
		return pay.ErrReconciliation
	}
	value.tender, value.cashProgress = t.Tender, progress.Cash
	value.tenderExpiresAt = t.ExpiresAt
	value.Tender = &TenderSummary{WalletPoints: t.Tender.WalletPoints, WalletApplied: t.Tender.WalletApplied, CashWalletApplied: t.Tender.CashWalletApplied, ExternalDue: t.Tender.ExternalDue}
	return nil
}

// The owning original intent is durable before tender effects. No new order
// columns or synthetic cash proof are needed to recover it after a restart.
func loadFoodTender(ctx context.Context, query foodQuerier, value *Order) error {
	var terms, progress []byte
	err := query.QueryRow(ctx, `SELECT authorized_terms,progress FROM food.place_intents WHERE id=$1 AND tenant_id=$2 AND country=$3 AND customer_identity_id=$4`, value.ID, value.tenantID, value.country, value.CustomerID).Scan(&terms, &progress)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var t foodPlaceTerms
	var p foodPlaceProgress
	if json.Unmarshal(terms, &t) != nil || json.Unmarshal(progress, &p) != nil {
		return pay.ErrReconciliation
	}
	if t.ID != value.ID || t.TenantID != value.tenantID || t.Country != value.country || t.CustomerID != value.CustomerID {
		return pay.ErrReconciliation
	}
	return applyFoodTender(value, t, p)
}

// Keep cancellation constructed from the same original terms as placement.
func foodOrderCashPurchase(value Order) purchasetender.CashPurchase {
	return purchasetender.CashPurchase{Scope: walletcash.Scope{TenantID: value.tenantID, Country: value.country, CustomerID: value.CustomerID}, Source: walletcash.Source{Kind: "FOOD", ID: value.ID}, Amount: value.tender.CashWalletApplied, ExpiresAt: value.tenderExpiresAt, Key: "food-place-cash-" + value.ID}
}
