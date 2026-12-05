package booking

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/purchasetender"
	"github.com/yazhsab/planext4u-backend/internal/supplierterms"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
	"github.com/yazhsab/planext4u-backend/internal/walletcash"
	"time"
)

var ErrTenderChanged = errors.New("service payment breakdown changed; review it again")

// SetMonetaryWallet enables reviewed authorizations only. Immutable legacy
// intents retain their original representation throughout recovery.
func (s *PostgresService) SetMonetaryWallet(w purchasetender.MonetaryWallet) { s.cash = w }
func hasBookingTenderRequest(r CreateBookingRequest) bool {
	return r.TenderFingerprint != "" || r.WalletPoints != 0 || r.CashWalletMinor != 0
}
func (s *PostgresService) TenderReady(ctx context.Context) error { return s.tenderReady(ctx, s.pool) }

// Existing durable intents bypass new-authorization readiness. When called in
// an authorization transaction, use that connection for booking owner reads.
func (s *PostgresService) tenderReady(ctx context.Context, query bookingQuerier) error {
	if s.cash == nil || s.supplierTerms == nil {
		return payment.ErrProviderUnavailable
	}
	if err := s.cash.PurchaseAuthorizationReady(ctx); err != nil {
		return errors.Join(payment.ErrProviderUnavailable, err)
	}
	points, ok := s.wallet.(interface {
		PurchaseAuthorizationReady(context.Context) error
		RedeemBefore(context.Context, wallet.Scope, string, string, int64, time.Time) (wallet.LedgerEntry, bool, error)
	})
	if !ok {
		return payment.ErrProviderUnavailable
	}
	if err := points.PurchaseAuthorizationReady(ctx); err != nil {
		return errors.Join(payment.ErrProviderUnavailable, err)
	}
	var ready bool
	if err := query.QueryRow(ctx, `SELECT to_regclass('booking.reviewed_purchase_terms') IS NOT NULL`).Scan(&ready); err != nil {
		return err
	}
	if !ready {
		return payment.ErrProviderUnavailable
	}
	return nil
}

func bookingTenderPlan(v createIntent, points, cash int64, method payment.Method) (purchasetender.Plan, error) {
	if v.Supplier == nil {
		return purchasetender.Plan{}, payment.ErrProviderUnavailable
	}
	// The cap is based on the actual deposit being purchased. Unpaid final
	// service value cannot authorize extra point redemption against a deposit.
	return purchasetender.New(purchasetender.Input{Gross: payment.Money{AmountMinor: v.Amount.AmountMinor, Currency: v.Amount.Currency}, CapBasisMinor: v.Amount.AmountMinor, PointValueMinor: v.Policy.WalletPointValueMinor, WalletPoints: points, CashWalletMinor: cash, VendorTier: v.Supplier.Tier, WalletRedemptionBasisPoints: v.Supplier.WalletRedemptionBasisPoints, Method: method})
}
func bookingTenderReview(v createIntent, p purchasetender.Plan) (purchasetender.Quote, error) {
	supplier := *v.Supplier
	supplier.SourceID, supplier.Fingerprint = "", ""
	// Capacity counters and ratings are operational observations, not consent
	// terms. Another customer reserving a different seat must not change this
	// owner's reviewed allocation or require a second payment authorization.
	return purchasetender.Review(p, v.Slot.ProviderVersion, v.ExpiresAt, struct {
		Scope                                                 Scope
		Hold, HoldFingerprint, OfferingID, ProviderID, SlotID string
		Price, Advance                                        Money
		Mode                                                  PaymentMode
		StartsAt, EndsAt                                      time.Time
		SlotPolicyVersion                                     string
		Policy                                                Policy
		Supplier                                              supplierterms.Snapshot
	}{v.Scope, v.Request.HoldID, v.Request.HoldQuoteFingerprint, v.Offering.ID, v.Offering.ProviderID, v.Slot.ID, v.Offering.Price, v.Offering.Advance, v.Offering.PaymentMode, v.Slot.StartsAt, v.Slot.EndsAt, v.Slot.PolicyVersion, v.Policy, supplier})
}

func (s *PostgresService) TenderQuote(scope Scope, holdID string, input purchasetender.QuoteRequest) (purchasetender.Quote, error) {
	if !postgresBookingScope(scope) || !postgresUUID(holdID) || input.WalletPoints < 0 || input.CashWalletMinor < 0 {
		return purchasetender.Quote{}, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(context.Background(), bookingOperationTimeout)
	defer cancel()
	if err := s.TenderReady(ctx); err != nil {
		return purchasetender.Quote{}, err
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return purchasetender.Quote{}, err
	}
	defer tx.Rollback(ctx)
	var status HoldStatus
	var v createIntent
	v.Scope = scope
	v.Request.HoldID = holdID
	err = tx.QueryRow(ctx, `SELECT slot_id::text,status,expires_at FROM booking.slot_holds WHERE id=$1 AND tenant_id=$2 AND country=$3 AND customer_identity_id=$4 FOR UPDATE`, holdID, scope.TenantID, scope.Country, scope.CustomerID).Scan(&v.Slot.ID, &status, &v.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return purchasetender.Quote{}, ErrHoldNotFound
	}
	if err != nil {
		return purchasetender.Quote{}, err
	}
	if status != HoldActive || !s.Now().Before(v.ExpiresAt) {
		return purchasetender.Quote{}, ErrHoldExpired
	}
	v.Offering, err = loadOfferingBySlot(ctx, tx, scope, v.Slot.ID)
	if err != nil {
		return purchasetender.Quote{}, err
	}
	if err = s.authorizeParticipants(ctx, tx, scope.TenantID, scope.Country, scope.CustomerID, v.Offering.ProviderID); err != nil {
		return purchasetender.Quote{}, err
	}
	v.Slot, err = loadSlot(ctx, tx, v.Slot.ID, scope, true, s.Now())
	if err != nil {
		return purchasetender.Quote{}, err
	}
	var fp string
	if err = tx.QueryRow(ctx, `SELECT fingerprint FROM booking.hold_price_quotes WHERE hold_id=$1 AND tenant_id=$2 AND country=$3 AND customer_identity_id=$4`, holdID, scope.TenantID, scope.Country, scope.CustomerID).Scan(&fp); err != nil {
		return purchasetender.Quote{}, err
	}
	v.Request.HoldQuoteFingerprint = fp
	if err = s.validateReviewedHoldPrice(ctx, tx, scope, v.Slot.ID, v.Offering, CreateBookingRequest{HoldID: holdID, HoldQuoteFingerprint: fp}); err != nil {
		return purchasetender.Quote{}, err
	}
	v.Policy, err = loadPolicy(ctx, tx, scope.TenantID, scope.Country)
	if err != nil {
		return purchasetender.Quote{}, err
	}
	v.Amount = v.Offering.Price
	if v.Offering.PaymentMode == PaymentAdvance {
		v.Amount = v.Offering.Advance
	}
	supplier, err := s.supplierTerms.AuthorizeInTransaction(ctx, tx, supplierterms.Request{TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID, SourceKind: "BOOKING", SourceID: holdID, PayeeID: v.Offering.ProviderID, Currency: v.Offering.Price.Currency, GrossMinor: v.Offering.Price.AmountMinor})
	if err != nil {
		return purchasetender.Quote{}, err
	}
	v.Supplier = &supplier
	method := purchasetender.ExternalMethod(v.Amount.Currency, v.Amount.AmountMinor, input.WalletPoints, v.Policy.WalletPointValueMinor, input.CashWalletMinor)
	p, err := bookingTenderPlan(v, input.WalletPoints, input.CashWalletMinor, method)
	if err != nil {
		return purchasetender.Quote{}, err
	}
	if input.CashWalletMinor > 0 {
		a, e := s.cash.Account(ctx, walletcash.Scope{TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID})
		if e != nil {
			return purchasetender.Quote{}, e
		}
		if a.Currency != p.Gross.Currency || a.RequiresReconciliation || a.DebtMinor != 0 || a.FundingHoldMinor != 0 {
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
			return purchasetender.Quote{}, payment.ErrProviderUnavailable
		}
		a, e := reader.Account(wallet.Scope{TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID})
		if e != nil {
			return purchasetender.Quote{}, e
		}
		if a.Balance < input.WalletPoints {
			return purchasetender.Quote{}, wallet.ErrInsufficientBalance
		}
	}
	return bookingTenderReview(v, p)
}

func bookingCashPurchase(v createIntent) purchasetender.CashPurchase {
	return purchasetender.CashPurchase{Scope: walletcash.Scope{TenantID: v.Scope.TenantID, Country: v.Scope.Country, CustomerID: v.Scope.CustomerID}, Source: walletcash.Source{Kind: "BOOKING", ID: v.ID}, Amount: v.Tender.CashWalletApplied, ExpiresAt: v.ExpiresAt, Key: createEffectKey(v, "cash")}
}
func bookingExternalAmount(v createIntent) payment.Money {
	if v.Tender != nil {
		return v.Tender.ExternalDue
	}
	return payment.Money{AmountMinor: v.Amount.AmountMinor, Currency: v.Amount.Currency}
}
func applyBookingTender(v *Booking, t createIntent) error {
	if t.Tender == nil {
		return nil
	}
	if t.Tender.Validate() != nil || t.Tender.Gross != (payment.Money{AmountMinor: v.AmountDue.AmountMinor, Currency: v.AmountDue.Currency}) || v.Payment.Method != t.Tender.PaymentMethod || v.Payment.Amount != t.Tender.ExternalDue || t.Progress.PaymentID != v.Payment.ID {
		return payment.ErrReconciliation
	}
	if t.Tender.WalletPoints > 0 && (v.walletDebit == nil || v.walletDebit.ID != t.Progress.WalletDebitID) || t.Tender.WalletPoints == 0 && (v.walletDebit != nil || t.Progress.WalletDebitID != "") {
		return payment.ErrReconciliation
	}
	v.tender, v.cashProgress = t.Tender, t.Progress.Cash
	v.Tender = &TenderSummary{WalletPoints: t.Tender.WalletPoints, WalletApplied: t.Tender.WalletApplied, CashWalletApplied: t.Tender.CashWalletApplied, ExternalDue: t.Tender.ExternalDue}
	return nil
}
func loadBookingTender(ctx context.Context, q bookingQuerier, v *Booking) error {
	var raw, progress []byte
	err := q.QueryRow(ctx, `SELECT authorized_terms,progress FROM booking.creation_intents WHERE id=$1 AND tenant_id=$2 AND country=$3 AND customer_identity_id=$4`, v.ID, v.scope.TenantID, v.scope.Country, v.scope.CustomerID).Scan(&raw, &progress)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var t createIntent
	if json.Unmarshal(raw, &t) != nil || json.Unmarshal(progress, &t.Progress) != nil || t.ID != v.ID || t.Scope != v.scope {
		return payment.ErrReconciliation
	}
	return applyBookingTender(v, t)
}

func (s *PostgresService) compensateBooking(ctx context.Context, v *Booking, reason string) error {
	if v.tender != nil && v.tender.CashWalletApplied.AmountMinor > 0 {
		p := purchasetender.CashPurchase{Scope: walletcash.Scope{TenantID: v.scope.TenantID, Country: v.scope.Country, CustomerID: v.scope.CustomerID}, Source: walletcash.Source{Kind: "BOOKING", ID: v.ID}, Amount: v.tender.CashWalletApplied, ExpiresAt: v.paymentExpiresAt, Key: createEffectKey(createIntent{ID: v.ID}, "cash")}
		if err := p.Cancel(ctx, s.cash, v.cashProgress); err != nil {
			return err
		}
	}
	return compensateUnfulfilledBooking(ctx, s.payments, s.wallet, v, reason)
}

// Use the caller's held transaction for source receipts; borrowing the owner
// pool here can deadlock when every connection is already in a transaction.
func (s *PostgresService) verifyBookingTender(ctx context.Context, query bookingQuerier, v Booking) error {
	if v.tender == nil {
		return nil
	}
	if v.tender.WalletPoints > 0 {
		var valid bool
		err := query.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM wallet.franchise_debit_receipts WHERE id=$1 AND tenant_id=$2 AND country=$3 AND customer_identity_id=$4 AND source_reference=$5 AND points=$6 AND unreversed)`, v.walletDebit.ID, v.scope.TenantID, v.scope.Country, v.scope.CustomerID, v.ID, v.tender.WalletPoints).Scan(&valid)
		if err != nil {
			return err
		}
		if !valid {
			return payment.ErrReconciliation
		}
	}
	if v.tender.CashWalletApplied.AmountMinor > 0 {
		p := purchasetender.CashPurchase{Scope: walletcash.Scope{TenantID: v.scope.TenantID, Country: v.scope.Country, CustomerID: v.scope.CustomerID}, Source: walletcash.Source{Kind: "BOOKING", ID: v.ID}, Amount: v.tender.CashWalletApplied, ExpiresAt: v.paymentExpiresAt, Key: createEffectKey(createIntent{ID: v.ID}, "cash")}
		return p.VerifyCommitted(ctx, s.cash, v.cashProgress, true)
	}
	return nil
}
