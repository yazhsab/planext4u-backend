//go:build integration

package checkout

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/settlementsource"
	"github.com/yazhsab/planext4u-backend/internal/walletcash"
)

func TestPostgresSettlementSourceBindsPurchasedVendorTermsAndActualMixedTender(t *testing.T) {
	testPostgresSettlementSource(t, "SETTLEMENT_SOURCE_DATABASE_TEST_URL", false)
}
func TestPostgresSettlementSourceDiscoveryAndAuthoritativeFactory(t *testing.T) {
	testPostgresSettlementSource(t, "SETTLEMENT_SOURCE_DISCOVERY_DATABASE_TEST_URL", true)
}
func testPostgresSettlementSource(t *testing.T, env string, discovery bool) {
	dsn := os.Getenv(env)
	if dsn == "" {
		t.Skip(env + " is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	root := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if root == "" {
		root = "../../migrations"
	}
	all, err := migrations.Discover(root)
	if err != nil {
		t.Fatal(err)
	}
	c, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	runner, _ := migrations.NewRunner(c.Conn())
	err = runner.Up(ctx, all, "all")
	c.Release()
	if err != nil {
		t.Fatal(err)
	}
	f := newPGPlaceFixture(t, pool)
	installQcommerceFixture(t, ctx, f)
	cash, err := walletcash.NewService(pool, f.payments, f.clock)
	if err != nil {
		t.Fatal(err)
	}
	cash.SetPayerResolver(func(context.Context, walletcash.Scope) (payment.Payer, error) {
		return payment.Payer{Name: "Synthetic customer"}, nil
	})
	f.service.deps.CashWallet = cash
	topup, _, err := cash.CreateTopup(ctx, cashScope(f.scope), "settlement-real-cash-funding", walletcash.TopupRequest{AmountMinor: 3000, Currency: "INR", PaymentMethod: payment.MethodRazorpay})
	if err != nil || topup.Payment == nil {
		t.Fatal(err)
	}
	f.capture(t, *topup.Payment)
	funded, _ := f.payments.Get(paymentScope(f.scope), topup.Payment.ID)
	if err = cash.ApplyProviderOutcome(ctx, funded); err != nil {
		t.Fatal(err)
	}
	quote, _, err := f.service.Quote(ctx, f.scope, "settlement-real-accepted-quote", QuoteRequest{CartRevision: 1, AddressID: f.quote.Address.ID, DeliverySlot: f.quote.Delivery.ID, WalletPoints: 400, CashWalletMinor: 3000})
	if err != nil {
		t.Fatal(err)
	}
	placed, _, err := f.service.Place(ctx, f.scope, f.key, quote.ID, payment.MethodRazorpay)
	if err != nil {
		t.Fatal(err)
	}
	f.capture(t, placed.Payment)
	paid, _ := f.payments.Get(paymentScope(f.scope), placed.Payment.ID)
	if err = f.service.ApplyProviderOutcome(ctx, "settlement-captured-original", paid); err != nil {
		t.Fatal(err)
	}
	current, err := f.orders.Get(orderScope(f.scope), placed.Order.ID)
	if err != nil {
		t.Fatal(err)
	}
	current = completeCashOrder(t, f, current)
	vendor := current.Snapshot.Lines[0].VendorID
	metadata, _ := json.Marshal(map[string]any{"order_checkout": current.Snapshot, "vendor_id": vendor, "reference_id": current.ID, "account_id": vendor, "application_role": "VENDOR", "source_kind": "CATALOG"})
	var normalized any
	d := json.NewDecoder(bytes.NewReader(metadata))
	d.UseNumber()
	if err = d.Decode(&normalized); err != nil {
		t.Fatal(err)
	}
	metadata, _ = json.Marshal(normalized)
	sum := sha256.Sum256(metadata)
	e := settlementsource.Entry{ID: uuid.NewString(), ReferenceID: current.ID, Kind: "VENDOR_ORDER_SETTLEMENT", GrossMinor: 20000, CommissionMinor: 2000, TaxMinor: 0, NetMinor: 18000, Currency: "INR", CalculationVersion: "order:" + current.Snapshot.PricingPolicyVersion + ":" + current.Snapshot.CommercialPolicyVersion, SourceKind: "CATALOG", SourceSnapshot: metadata, SourceFingerprint: hex.EncodeToString(sum[:])}
	scope := settlementsource.Scope{TenantID: f.scope.TenantID, Country: "IN", AccountID: vendor, ApplicationRole: "VENDOR"}
	if discovery {
		t.Run("bounded-catch-up-discovers-source-and-derives-its-own-amounts", func(t *testing.T) {
			tx, er := pool.Begin(ctx)
			if er != nil {
				t.Fatal(er)
			}
			defer tx.Rollback(ctx)
			if _, er = tx.Exec(ctx, `SET LOCAL ROLE planext4u_fulfillment_runtime`); er != nil {
				t.Fatal(er)
			}
			candidates, er := settlementsource.DiscoverSupplierSources(ctx, tx, "", 1)
			if er != nil || len(candidates) != 1 || candidates[0].SourceID != current.ID || candidates[0].AccountID != vendor {
				t.Fatal("completed original source not discoverable", candidates, er)
			}
			more, er := settlementsource.DiscoverSupplierSources(ctx, tx, candidates[0].Key, 1)
			if er != nil || len(more) != 0 {
				t.Fatal("catch-up cursor did not bound scan", more, er)
			}
			derived, er := settlementsource.LoadSupplierPayable(ctx, tx, scope, "CATALOG", current.ID)
			if er != nil || derived.ID != "" || derived.GrossMinor != e.GrossMinor || derived.CommissionMinor != e.CommissionMinor || derived.NetMinor != e.NetMinor || derived.SourceFingerprint != e.SourceFingerprint {
				t.Fatal("factory trusted arbitrary gross or changed purchased source", derived, er)
			}
		})
	}
	_, err = pool.Exec(ctx, `INSERT INTO fulfillment.ledger_entries(id,tenant_id,country,account_identity_id,reference_id,kind,gross_minor,commission_minor,tax_minor,net_minor,currency,calculation_version,available_at,created_at,source_kind,source_snapshot,source_fingerprint) VALUES($1,$2,'IN',$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$12,$13,$14,$15)`, e.ID, f.scope.TenantID, vendor, e.ReferenceID, e.Kind, e.GrossMinor, e.CommissionMinor, e.TaxMinor, e.NetMinor, e.Currency, e.CalculationVersion, f.clock(), e.SourceKind, e.SourceSnapshot, e.SourceFingerprint)
	if err != nil {
		t.Fatal(err)
	}
	if discovery {
		t.Run("credited-source-is-excluded-from-repeated-catch-up", func(t *testing.T) {
			tx, _ := pool.Begin(ctx)
			defer tx.Rollback(ctx)
			candidates, er := settlementsource.DiscoverSupplierSources(ctx, tx, "", 10)
			if er != nil || len(candidates) != 0 {
				t.Fatal("canonical earning rediscovered", candidates, er)
			}
		})
	}
	validate := func(s settlementsource.Scope, entries []settlementsource.Entry) (settlementsource.Snapshot, error) {
		t.Helper()
		tx, er := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
		if er != nil {
			t.Fatal(er)
		}
		defer tx.Rollback(ctx)
		if _, er = tx.Exec(ctx, `SET LOCAL ROLE planext4u_fulfillment_runtime`); er != nil {
			t.Fatal(er)
		}
		return settlementsource.Validate(ctx, tx, s, entries)
	}
	valid, err := validate(scope, []settlementsource.Entry{e})
	if err != nil || valid.AmountMinor != 18000 || valid.Currency != "INR" || len(valid.Fingerprint) != 64 {
		t.Fatal("real original supplier liability rejected", valid, err)
	}
	for _, role := range []string{"planext4u_admin_runtime", "planext4u_fulfillment_runtime"} {
		tx, _ := pool.Begin(ctx)
		_, err = tx.Exec(ctx, `SET LOCAL ROLE `+role)
		if err != nil {
			t.Fatal(err)
		}
		got, er := settlementsource.Validate(ctx, tx, scope, []settlementsource.Entry{e})
		tx.Rollback(ctx)
		if er != nil || got != valid {
			t.Fatal("reader grants or authority not stable", role, got, er)
		}
	}
	t.Run("caller-cannot-reprice-or-duplicate-earned-source", func(t *testing.T) {
		for _, change := range []func(*settlementsource.Entry){func(v *settlementsource.Entry) { v.GrossMinor++; v.NetMinor++ }, func(v *settlementsource.Entry) { v.SourceFingerprint = "" }, func(v *settlementsource.Entry) { v.SourceKind = "FOOD" }, func(v *settlementsource.Entry) { v.Kind = "MANUAL_CREDIT" }, func(v *settlementsource.Entry) { v.ReferenceID = uuid.NewString() }} {
			bad := e
			change(&bad)
			if _, er := validate(scope, []settlementsource.Entry{bad}); !errors.Is(er, settlementsource.ErrIneligible) {
				t.Fatal("invalid ledger funded cash", bad, er)
			}
		}
		if _, er := validate(scope, []settlementsource.Entry{e, e}); !errors.Is(er, settlementsource.ErrIneligible) {
			t.Fatal("duplicate source funded twice", er)
		}
		wrong := scope
		wrong.AccountID = uuid.NewString()
		if _, er := validate(wrong, []settlementsource.Entry{e}); !errors.Is(er, settlementsource.ErrIneligible) {
			t.Fatal("wrong payee funded cash", er)
		}
	})
	t.Run("original-accepted-terms-bind-coordinated-source-and-ledger-corruption", func(t *testing.T) {
		tx, _ := pool.Begin(ctx)
		defer tx.Rollback(ctx)
		_, er := tx.Exec(ctx, `UPDATE ordering.orders SET checkout_snapshot=jsonb_set(checkout_snapshot,'{lines,0,vendor_id}',to_jsonb($2::text)) WHERE id=$1`, current.ID, uuid.NewString())
		if er != nil {
			t.Fatal(er)
		}
		_, er = tx.Exec(ctx, `SET LOCAL ROLE planext4u_fulfillment_runtime`)
		if er != nil {
			t.Fatal(er)
		}
		if _, er = settlementsource.Validate(ctx, tx, scope, []settlementsource.Entry{e}); !errors.Is(er, settlementsource.ErrIneligible) {
			t.Fatal("changed purchased supplier remained payable", er)
		}
	})
	t.Run("matching-forged-source-and-ledger-cannot-reduce-original-commission", func(t *testing.T) {
		var changed order.CheckoutSnapshot
		raw, _ := json.Marshal(current.Snapshot)
		if er := json.Unmarshal(raw, &changed); er != nil {
			t.Fatal(er)
		}
		changed.Lines[0].CommissionMinor = 1000
		forged, _ := json.Marshal(map[string]any{"order_checkout": changed, "vendor_id": vendor, "reference_id": current.ID, "account_id": vendor, "application_role": "VENDOR", "source_kind": "CATALOG"})
		var value any
		decoder := json.NewDecoder(bytes.NewReader(forged))
		decoder.UseNumber()
		if er := decoder.Decode(&value); er != nil {
			t.Fatal(er)
		}
		forged, _ = json.Marshal(value)
		hash := sha256.Sum256(forged)
		bad := e
		bad.CommissionMinor = 1000
		bad.NetMinor = 19000
		bad.SourceSnapshot = forged
		bad.SourceFingerprint = hex.EncodeToString(hash[:])
		tx, _ := pool.Begin(ctx)
		defer tx.Rollback(ctx)
		changedRaw, _ := json.Marshal(changed)
		if _, er := tx.Exec(ctx, `UPDATE ordering.orders SET checkout_snapshot=$2 WHERE id=$1`, current.ID, changedRaw); er != nil {
			t.Fatal(er)
		}
		if _, er := tx.Exec(ctx, `UPDATE fulfillment.ledger_entries SET commission_minor=1000,net_minor=19000,source_snapshot=$2,source_fingerprint=$3 WHERE id=$1`, e.ID, forged, bad.SourceFingerprint); er != nil {
			t.Fatal(er)
		}
		if _, er := tx.Exec(ctx, `SET LOCAL ROLE planext4u_fulfillment_runtime`); er != nil {
			t.Fatal(er)
		}
		if _, er := settlementsource.Validate(ctx, tx, scope, []settlementsource.Entry{bad}); !errors.Is(er, settlementsource.ErrIneligible) {
			t.Fatal("current matching source and ledger overrode original purchased commission", er)
		}
	})
	t.Run("source-mutation-waits-for-payout-authorization-transaction", func(t *testing.T) {
		tx, er := pool.Begin(ctx)
		if er != nil {
			t.Fatal(er)
		}
		defer tx.Rollback(ctx)
		if _, er = tx.Exec(ctx, `SET LOCAL ROLE planext4u_fulfillment_runtime`); er != nil {
			t.Fatal(er)
		}
		if _, er = settlementsource.Validate(ctx, tx, scope, []settlementsource.Entry{e}); er != nil {
			t.Fatal(er)
		}
		other, er := pool.Begin(ctx)
		if er != nil {
			t.Fatal(er)
		}
		defer other.Rollback(ctx)
		if _, er = other.Exec(ctx, `SET LOCAL lock_timeout='100ms'`); er != nil {
			t.Fatal(er)
		}
		if _, er = other.Exec(ctx, `UPDATE ordering.orders SET updated_at=updated_at WHERE id=$1`, current.ID); er == nil {
			t.Fatal("source changed before recipient reservation committed")
		}
		if er = tx.Commit(ctx); er != nil {
			t.Fatal(er)
		}
	})
	t.Run("dependency-denial-is-not-a-confirmed-source-shortfall", func(t *testing.T) {
		tx, er := pool.Begin(ctx)
		if er != nil {
			t.Fatal(er)
		}
		defer tx.Rollback(ctx)
		if _, er = tx.Exec(ctx, `REVOKE SELECT ON payment.franchise_payment_receipts FROM planext4u_fulfillment_runtime`); er != nil {
			t.Fatal(er)
		}
		if _, er = tx.Exec(ctx, `SET LOCAL ROLE planext4u_fulfillment_runtime`); er != nil {
			t.Fatal(er)
		}
		_, er = settlementsource.Validate(ctx, tx, scope, []settlementsource.Entry{e})
		var pg *pgconn.PgError
		if errors.Is(er, settlementsource.ErrIneligible) || !errors.As(er, &pg) || pg.Code != "42501" {
			t.Fatal("dependency outage mislabeled as financial authority loss", er)
		}
	})
	t.Run("live-points-refund-invalidates-vendor-payout-without-changing-historic-cash", func(t *testing.T) {
		_, _, er := f.points.ReverseDebit(walletScope(f.scope), "settlement-return-original-points", placed.WalletDebit.ID, placed.Payment.OrderReference)
		if er != nil {
			t.Fatal(er)
		}
		if _, er = validate(scope, []settlementsource.Entry{e}); !errors.Is(er, settlementsource.ErrIneligible) {
			t.Fatal("refunded tender funded goods payout", er)
		}
		var net int64
		if er = pool.QueryRow(ctx, `SELECT net_minor FROM fulfillment.ledger_entries WHERE id=$1`, e.ID).Scan(&net); er != nil || net != 18000 {
			t.Fatal("source invalidation erased historical payable", net, er)
		}
	})
}
