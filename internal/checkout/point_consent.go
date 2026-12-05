package checkout

import (
	"context"
	"errors"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

const pointPurchaseDeadlineVersion = "point-purchase-expiry-v1"

type pointPurchaseDeadlineAuthority interface {
	PurchaseAuthorizationReady(context.Context) error
	RedeemBefore(context.Context, wallet.Scope, string, string, int64, time.Time) (wallet.LedgerEntry, bool, error)
}

func (s *Service) pointConsentReady(ctx context.Context) error {
	authority, ok := s.deps.Wallet.(pointPurchaseDeadlineAuthority)
	if !ok {
		return payment.ErrProviderUnavailable
	}
	if _, ok := s.store.(placeIntentStore); !ok {
		return payment.ErrProviderUnavailable
	}
	if err := authority.PurchaseAuthorizationReady(ctx); err != nil {
		return errors.Join(payment.ErrProviderUnavailable, err)
	}
	return nil
}

// Recovery follows the originally purchased version, not today's runtime flag.
// Marker-empty durable intents keep their legacy command and fingerprint. A
// marked intent can never downgrade to an unbounded first points debit.
func (s *Service) redeemPlacePoints(ctx context.Context, v placeIntent) (wallet.LedgerEntry, bool, error) {
	scope := wallet.Scope{TenantID: v.Scope.TenantID, Country: v.Scope.Country, CustomerID: v.Scope.CustomerID}
	if v.PointAuthorizationVersion == "" {
		return s.deps.Wallet.Redeem(scope, placeStep(v, "wallet"), v.Reference, v.Quote.WalletPointsRedeemed)
	}
	if v.PointAuthorizationVersion != pointPurchaseDeadlineVersion {
		return wallet.LedgerEntry{}, false, payment.ErrReconciliation
	}
	if err := s.pointConsentReady(ctx); err != nil {
		return wallet.LedgerEntry{}, false, err
	}
	return s.deps.Wallet.(pointPurchaseDeadlineAuthority).RedeemBefore(ctx, scope, placeStep(v, "wallet"), v.Reference, v.Quote.WalletPointsRedeemed, v.Quote.ExpiresAt)
}
