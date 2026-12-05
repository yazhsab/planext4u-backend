//go:build integration

package integrationfixture

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/walletcash"
)

func RuntimePool(t *testing.T, ctx context.Context, root *pgxpool.Pool, role string) *pgxpool.Pool {
	t.Helper()
	cfg := root.Config()
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, err := c.Exec(ctx, "SET ROLE "+pgx.Identifier{role}.Sanitize())
		return err
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// CashWallet uses the real restricted wallet owner and actual payment authority.
// No monetary balances are inserted directly by the acceptance fixture.
func CashWallet(t *testing.T, ctx context.Context, root *pgxpool.Pool, payments walletcash.PaymentService, clock func() time.Time) *walletcash.Service {
	t.Helper()
	s, err := walletcash.NewService(RuntimePool(t, ctx, root, "planext4u_wallet_runtime"), payments, clock)
	if err != nil {
		t.Fatal(err)
	}
	s.SetPayerResolver(func(context.Context, walletcash.Scope) (payment.Payer, error) {
		return payment.Payer{Name: "Synthetic purchase customer", Email: "synthetic-cash@example.test"}, nil
	})
	return s
}

func FundCash(t *testing.T, ctx context.Context, s *walletcash.Service, scope walletcash.Scope, amount int64, capture func(payment.Payment) payment.Payment) {
	t.Helper()
	currency, method := "INR", payment.MethodRazorpay
	if scope.Country == "NG" {
		currency, method = "NGN", payment.MethodPaystack
	}
	topup, _, err := s.CreateTopup(ctx, scope, "actual-funding-"+scope.CustomerID, walletcash.TopupRequest{AmountMinor: amount, Currency: currency, PaymentMethod: method})
	if err != nil || topup.Payment == nil {
		t.Fatal("cash funding initialization", topup, err)
	}
	if err = s.ApplyProviderOutcome(ctx, capture(*topup.Payment)); err != nil {
		t.Fatal("verified cash funding", err)
	}
	a, err := s.Account(ctx, scope)
	if err != nil || a.AvailableMinor != amount || a.RequiresReconciliation {
		t.Fatal("actual cash funding unavailable", a, err)
	}
}
