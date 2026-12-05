package checkout

import (
	"context"
	"errors"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/walletcash"
)

type MonetaryWallet interface {
	Account(context.Context, walletcash.Scope) (walletcash.Account, error)
	Reserve(context.Context, walletcash.Scope, string, walletcash.Source, payment.Money) (walletcash.Reservation, bool, error)
	Commit(context.Context, walletcash.Scope, string, string) (walletcash.Entry, bool, error)
	Release(context.Context, walletcash.Scope, string, string) (walletcash.Reservation, bool, error)
	Refund(context.Context, walletcash.Scope, string, string, walletcash.Source, payment.Money) (walletcash.Entry, bool, error)
	LookupPurchase(context.Context, walletcash.Scope, walletcash.Source) (walletcash.Reservation, *walletcash.Entry, bool, error)
}

type cashPurchaseDeadlineAuthority interface {
	PurchaseAuthorizationReady(context.Context) error
	ReserveBefore(context.Context, walletcash.Scope, string, walletcash.Source, payment.Money, time.Time) (walletcash.Reservation, bool, error)
	CommitBefore(context.Context, walletcash.Scope, string, string, time.Time) (walletcash.Entry, bool, error)
}

const cashPurchaseDeadlineVersion = "cash-purchase-expiry-v1"

func (s *Service) reservePlaceCash(ctx context.Context, v placeIntent) (walletcash.Reservation, bool, error) {
	amount := payment.Money{AmountMinor: quoteCash(v.Quote), Currency: v.Quote.Total.Currency}
	if v.CashAuthorizationVersion == "" {
		return s.deps.CashWallet.Reserve(ctx, cashScope(v.Scope), placeStep(v, "cash-reserve"), cashSource(v.Reference), amount)
	}
	a, ok := s.deps.CashWallet.(cashPurchaseDeadlineAuthority)
	if !ok || v.CashAuthorizationVersion != cashPurchaseDeadlineVersion {
		return walletcash.Reservation{}, false, payment.ErrProviderUnavailable
	}
	return a.ReserveBefore(ctx, cashScope(v.Scope), placeStep(v, "cash-reserve"), cashSource(v.Reference), amount, v.Quote.ExpiresAt)
}
func (s *Service) commitPlaceCash(ctx context.Context, v placeIntent, id string) (walletcash.Entry, bool, error) {
	if v.CashAuthorizationVersion == "" {
		return s.deps.CashWallet.Commit(ctx, cashScope(v.Scope), placeStep(v, "cash-commit"), id)
	}
	a, ok := s.deps.CashWallet.(cashPurchaseDeadlineAuthority)
	if !ok || v.CashAuthorizationVersion != cashPurchaseDeadlineVersion {
		return walletcash.Entry{}, false, payment.ErrProviderUnavailable
	}
	return a.CommitBefore(ctx, cashScope(v.Scope), placeStep(v, "cash-commit"), id, v.Quote.ExpiresAt)
}

func cashScope(scope Scope) walletcash.Scope {
	return walletcash.Scope{TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID}
}
func cashSource(reference string) walletcash.Source {
	return walletcash.Source{Kind: "CATALOG", ID: reference}
}
func quoteCash(q Quote) int64 {
	if q.CashWalletApplied == nil {
		return 0
	}
	return q.CashWalletApplied.AmountMinor
}
func (s *Service) quoteCashTender(ctx context.Context, scope Scope, q *Quote, requested int64, mode WalletMode) error {
	if requested == 0 {
		return nil
	}
	if s.deps.CashWallet == nil || mode != WalletHybrid {
		return ErrPaymentMethod
	}
	deadline, ok := s.deps.CashWallet.(cashPurchaseDeadlineAuthority)
	if !ok {
		return payment.ErrProviderUnavailable
	}
	if err := deadline.PurchaseAuthorizationReady(ctx); err != nil {
		return errors.Join(payment.ErrProviderUnavailable, err)
	}
	if _, ok := s.store.(placeIntentStore); !ok {
		return payment.ErrProviderUnavailable
	}
	if requested < 0 || requested > q.Total.AmountMinor {
		return ErrInvalidRequest
	}
	a, err := s.deps.CashWallet.Account(ctx, cashScope(scope))
	if err != nil {
		return err
	}
	if a.Currency != q.Total.Currency || a.RequiresReconciliation {
		return walletcash.ErrReview
	}
	if requested > a.AvailableMinor {
		return walletcash.ErrInsufficient
	}
	q.CashWalletApplied = &Money{AmountMinor: requested, Currency: q.Total.Currency}
	q.Total.AmountMinor -= requested
	q.PaymentMethods = paymentMethods(scope.Country, q.Total.AmountMinor, mode)
	return nil
}

func (s *Service) compensateUnpublishedCash(ctx context.Context, intent placeIntent) error {
	if quoteCash(intent.Quote) == 0 {
		return nil
	}
	if s.deps.CashWallet == nil {
		return payment.ErrProviderUnavailable
	}
	r, debit, found, err := s.deps.CashWallet.LookupPurchase(ctx, cashScope(intent.Scope), cashSource(intent.Reference))
	if err != nil || !found {
		return err
	}
	if debit != nil && r.RefundedMinor < r.Amount.AmountMinor {
		amount := r.Amount
		amount.AmountMinor -= r.RefundedMinor
		_, _, err = s.deps.CashWallet.Refund(ctx, cashScope(intent.Scope), placeStep(intent, "cash-reverse"), debit.ID, cashSource(intent.Reference), amount)
	} else if r.State == "RESERVED" {
		_, _, err = s.deps.CashWallet.Release(ctx, cashScope(intent.Scope), placeStep(intent, "cash-release"), r.ID)
	}
	return err
}
func (s *Service) refundCash(ctx context.Context, scope Scope, key string, current order.Order, minor int64) (*walletcash.Entry, error) {
	if minor == 0 {
		return nil, nil
	}
	if s.deps.CashWallet == nil || current.Snapshot.CashTender == nil || current.Snapshot.CashTender.DebitID == "" || minor < 0 || minor > current.Snapshot.CashTender.Amount.AmountMinor {
		return nil, payment.ErrReconciliation
	}
	e, _, err := s.deps.CashWallet.Refund(ctx, cashScope(scope), key, current.Snapshot.CashTender.DebitID, cashSource(current.Snapshot.CheckoutReference), payment.Money{AmountMinor: minor, Currency: current.Snapshot.Total.Currency})
	if err != nil {
		return nil, err
	}
	return &e, nil
}
func (s *Service) verifyCashPurchase(ctx context.Context, scope Scope, current order.Order) error {
	tender := current.Snapshot.CashTender
	if tender == nil {
		return nil
	}
	if s.deps.CashWallet == nil {
		return payment.ErrProviderUnavailable
	}
	r, debit, found, err := s.deps.CashWallet.LookupPurchase(ctx, cashScope(scope), cashSource(current.Snapshot.CheckoutReference))
	if err != nil {
		return err
	}
	if !found || debit == nil || debit.ID != tender.DebitID || r.State != "COMMITTED" || r.RefundedMinor != 0 || r.Amount != (payment.Money{AmountMinor: tender.Amount.AmountMinor, Currency: tender.Amount.Currency}) {
		return payment.ErrReconciliation
	}
	a, err := s.deps.CashWallet.Account(ctx, cashScope(scope))
	if err != nil {
		return err
	}
	if a.RequiresReconciliation {
		return walletcash.ErrReview
	}
	return nil
}

func cashRecoverable(err error) bool {
	return errors.Is(err, walletcash.ErrPending) || errors.Is(err, walletcash.ErrReview)
}
