//go:build integration

package payment

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

func TestPostgresWalletRefundRequiresOriginalScopedFullReversalReceipt(t *testing.T) {
	dsn := os.Getenv("WALLET_REFUND_DATABASE_TEST_URL")
	if dsn == "" {
		t.Skip("WALLET_REFUND_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	connection, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Release()
	catalogue, err := migrations.Discover("../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	runner, err := migrations.NewRunner(connection.Conn())
	if err != nil {
		t.Fatal(err)
	}
	if err = runner.Up(ctx, catalogue, "all"); err != nil {
		t.Fatal(err)
	}
	connection.Release()
	now := time.Now().UTC().Truncate(time.Microsecond)
	clock := func() time.Time { return now }
	points, err := wallet.NewPostgresService(pool, clock, wallet.RewardPolicy{}, wallet.Program{})
	if err != nil {
		t.Fatal(err)
	}
	payments, err := NewPostgresService(pool, clock, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	type fixture struct {
		scope       Scope
		walletScope wallet.Scope
		source      string
		value       Payment
		debit       wallet.LedgerEntry
	}
	newFixture := func() fixture {
		t.Helper()
		f := fixture{scope: Scope{TenantID: uuid.NewString(), Country: "IN", CustomerID: uuid.NewString()}, source: uuid.NewString()}
		f.walletScope = wallet.Scope{TenantID: f.scope.TenantID, Country: f.scope.Country, CustomerID: f.scope.CustomerID}
		if _, _, err := points.Credit(f.walletScope, "wallet-refund-fixture-credit", "FIXTURE", "synthetic-reward", 1000, now.Add(24*time.Hour)); err != nil {
			t.Fatal(err)
		}
		f.debit, _, err = points.Redeem(f.walletScope, "wallet-refund-original-debit", f.source, 100)
		if err != nil {
			t.Fatal(err)
		}
		f.value, _, err = payments.Create(f.scope, "wallet-refund-original-payment", f.source, MethodWallet, Money{AmountMinor: 10000, Currency: "INR"})
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	f := newFixture()
	if _, err = payments.FinalizeWalletRefund(ctx, f.scope, f.value.ID, f.debit.ID, f.value.Amount); !errors.Is(err, ErrProviderUnavailable) {
		t.Fatalf("missing authority accepted: %v", err)
	}
	if err = payments.SetWalletRefundAuthority(points); err != nil {
		t.Fatal(err)
	}
	if _, err = payments.FinalizeWalletRefund(ctx, f.scope, f.value.ID, f.debit.ID, f.value.Amount); !errors.Is(err, ErrReconciliation) {
		t.Fatalf("unreversed debit accepted: %v", err)
	}
	if _, _, err = points.RefundDebit(f.walletScope, "wallet-refund-first-half", f.debit.ID, f.source, 40); err != nil {
		t.Fatal(err)
	}
	if _, err = payments.FinalizeWalletRefund(ctx, f.scope, f.value.ID, f.debit.ID, f.value.Amount); !errors.Is(err, ErrReconciliation) {
		t.Fatalf("partial reversal accepted: %v", err)
	}
	if _, _, err = points.ReverseDebit(f.walletScope, "wallet-refund-remainder", f.debit.ID, f.source); err != nil {
		t.Fatal(err)
	}
	receipt, err := points.VerifyFullDebitRefund(ctx, f.walletScope, f.debit.ID, f.source)
	if err != nil || len(receipt.Reversals) != 2 || !wallet.ValidFullDebitRefund(receipt, f.walletScope, f.debit.ID, f.source) {
		t.Fatalf("full receipt: %+v %v", receipt, err)
	}
	for _, other := range []Scope{{TenantID: uuid.NewString(), Country: "IN", CustomerID: f.scope.CustomerID}, {TenantID: f.scope.TenantID, Country: "NG", CustomerID: f.scope.CustomerID}, {TenantID: f.scope.TenantID, Country: "IN", CustomerID: uuid.NewString()}} {
		if _, err = payments.FinalizeWalletRefund(ctx, other, f.value.ID, f.debit.ID, f.value.Amount); !errors.Is(err, ErrPaymentNotFound) {
			t.Fatalf("wrong scoped payment accepted: %+v %v", other, err)
		}
	}
	wrong := f.value.Amount
	wrong.AmountMinor--
	if _, err = payments.FinalizeWalletRefund(ctx, f.scope, f.value.ID, f.debit.ID, wrong); !errors.Is(err, ErrReconciliation) {
		t.Fatalf("partial money accepted: %v", err)
	}
	var group sync.WaitGroup
	failures := make(chan error, 8)
	for range 8 {
		group.Add(1)
		go func() {
			defer group.Done()
			value, err := payments.FinalizeWalletRefund(ctx, f.scope, f.value.ID, f.debit.ID, f.value.Amount)
			if err != nil {
				failures <- err
			} else if value.Status != StatusRefunded || value.RefundAmount == nil || *value.RefundAmount != f.value.Amount || value.ProviderRefundReference != "" {
				failures <- ErrReconciliation
			}
		}()
	}
	group.Wait()
	close(failures)
	for err := range failures {
		t.Fatal(err)
	}
	restarted, _ := NewPostgresService(pool, clock, nil, nil)
	_ = restarted.SetWalletRefundAuthority(points)
	if value, err := restarted.FinalizeWalletRefund(ctx, f.scope, f.value.ID, f.debit.ID, f.value.Amount); err != nil || value.Status != StatusRefunded {
		t.Fatalf("restart replay: %+v %v", value, err)
	}
	var count int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM payment.wallet_refund_receipts WHERE payment_id=$1`, f.value.ID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("receipt count %d %v", count, err)
	}
	// A second wallet payment cannot consume the same points refund evidence.
	duplicate, _, err := payments.Create(f.scope, "wallet-refund-duplicate-payment", f.source, MethodWallet, f.value.Amount)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = payments.FinalizeWalletRefund(ctx, f.scope, duplicate.ID, f.debit.ID, duplicate.Amount); !errors.Is(err, ErrReconciliation) {
		t.Fatalf("debit receipt reused for another payment: %v", err)
	}
	otherDebit, _, err := points.Redeem(f.walletScope, "wallet-refund-other-debit", f.source, 100)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = points.ReverseDebit(f.walletScope, "wallet-refund-other-reversal", otherDebit.ID, f.source); err != nil {
		t.Fatal(err)
	}
	if _, err = payments.FinalizeWalletRefund(ctx, f.scope, f.value.ID, otherDebit.ID, f.value.Amount); !errors.Is(err, ErrReconciliation) {
		t.Fatalf("finalized payment rebound to another debit: %v", err)
	}
	for _, mode := range []string{"wrong-source", "missing-allocation", "counter-without-ledger", "foreign-debit", "non-wallet"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture()
			debitID := f.debit.ID
			switch mode {
			case "wrong-source":
				_, _, err = points.ReverseDebit(f.walletScope, "wallet-refund-wrong-source", f.debit.ID, "another-order")
			case "missing-allocation":
				_, _, err = points.ReverseDebit(f.walletScope, "wallet-refund-full", f.debit.ID, f.source)
				if err == nil {
					_, err = pool.Exec(ctx, `DELETE FROM wallet.debit_allocations WHERE debit_entry_id=$1`, f.debit.ID)
				}
			case "counter-without-ledger":
				_, err = pool.Exec(ctx, `UPDATE wallet.debit_allocations SET refunded_points=allocated_points WHERE debit_entry_id=$1`, f.debit.ID)
			case "foreign-debit":
				foreign := newFixture()
				debitID = foreign.debit.ID
				_, _, err = points.ReverseDebit(foreign.walletScope, "wallet-refund-full", foreign.debit.ID, foreign.source)
			case "non-wallet":
				_, _, err = points.ReverseDebit(f.walletScope, "wallet-refund-full", f.debit.ID, f.source)
				if err == nil {
					f.value, _, err = payments.Create(f.scope, "wallet-refund-cod-payment", f.source, MethodCOD, f.value.Amount)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err = payments.FinalizeWalletRefund(ctx, f.scope, f.value.ID, debitID, f.value.Amount); !errors.Is(err, ErrReconciliation) {
				t.Fatalf("unproven refund accepted: %v", err)
			}
		})
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `SET LOCAL ROLE planext4u_payment_runtime`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `UPDATE payment.wallet_refund_receipts SET points=points+1`); err == nil {
		t.Fatal("runtime can modify immutable receipt")
	}
	_ = tx.Rollback(ctx)
}
