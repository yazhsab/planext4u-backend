//go:build integration

package food

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	pay "github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/purchasetender"
	"github.com/yazhsab/planext4u-backend/internal/settlementsource"
	"github.com/yazhsab/planext4u-backend/internal/supplierterms"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

func TestPostgresFoodOriginalSupplierTermsSurviveLostAcknowledgementAndPolicyChanges(t *testing.T) {
	ctx, pool := integrationfixture.Database(t, "SUPPLIER_TERMS_DATABASE_TEST_URL")
	seedPostgresFood(t, ctx, pool, time.Now().UTC())
	f := newFoodPlaceFixture(t, pool)
	policyService, _ := supplierterms.NewService(pool, f.clock)
	f.service.SetSupplierTermsAuthorizer(policyService)
	if _, _, err := f.service.CreateOrder(f.actor, f.key, f.request("WALLET")); !errors.Is(err, supplierterms.ErrUnavailable) {
		t.Fatal("missing agreement charged a customer", err)
	}
	f.assertMoney(t, 0, 0, 1000)
	policyService, auth, policy := integrationfixture.SupplierAuthority(t, ctx, pool, f.clock, f.actor.TenantID, f.actor.Subject, foodOwnerOne, "FOOD")
	f.service.SetSupplierTermsAuthorizer(policyService)
	// New points authorizations use the accepted cap and immutable deadline;
	// recovering an already durable source still freezes that original policy.
	rate := int64(4000)
	policy.ExpectedRevision, policy.Version = 1, "supplier-food-rewards-v2"
	policy.TierRates[0].WalletRedemptionBasisPoints = &rate
	auth.ChangeID = uuid.NewString()
	integrationfixture.PublishSupplier(t, ctx, policyService, auth, policy)
	f.service.SetMonetaryWallet(integrationfixture.CashWallet(t, ctx, pool, f.payments, f.clock))
	review, err := f.service.TenderQuote(f.actor, f.cart.ID, purchasetender.QuoteRequest{WalletPoints: 80})
	if err != nil {
		t.Fatal(err)
	}
	req := CreateOrderRequest{CartID: f.cart.ID, PaymentMethod: string(review.PaymentMethod), WalletPoints: review.WalletPoints, CartRevision: review.SourceRevision, TenderFingerprint: review.Fingerprint}
	f.service.wallet = &foodPointsLostACK{PostgresService: f.points}
	if _, _, err := f.service.CreateOrder(f.actor, f.key, req); !errors.Is(err, ErrPlacementPending) {
		t.Fatal("lost acknowledgement not recoverable", err)
	}
	var before []byte
	if err := pool.QueryRow(ctx, `SELECT authorized_terms->'Supplier' FROM food.place_intents WHERE customer_identity_id=$1`, f.actor.Subject).Scan(&before); err != nil {
		t.Fatal(err)
	}
	var frozen supplierterms.Snapshot
	if json.Unmarshal(before, &frozen) != nil || frozen.PayeeID != foodOwnerOne || frozen.GrossMinor != f.cart.Subtotal.AmountMinor || frozen.CommissionBasisPoints != 1000 || frozen.TaxMinor != 0 {
		t.Fatal("wrong original restaurant agreement", frozen)
	}
	policy.ExpectedRevision = 2
	policy.Version = "supplier-agreement-v3"
	policy.TierRates[0].CommissionBasisPoints = 2000
	auth.ChangeID = uuid.NewString()
	integrationfixture.PublishSupplier(t, ctx, policyService, auth, policy)
	f.restart(t)
	f.service.SetSupplierTermsAuthorizer(policyService)
	f.advance(3 * time.Second)
	if n, err := f.service.RecoverPlaceIntents(ctx, 10); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	current, replay, err := f.service.CreateOrder(f.actor, f.key, req)
	if err != nil || !replay {
		t.Fatal(err)
	}
	f.assertMoney(t, 1, 1, 920)
	if err = f.service.ApplyProviderOutcome(ctx, f.capture(t, f.payment(t))); err != nil {
		t.Fatal(err)
	}
	current, err = f.service.Order(f.actor, current.ID)
	if err != nil {
		t.Fatal(err)
	}
	vendor := Actor{TenantID: f.actor.TenantID, Country: "IN", Subject: foodOwnerOne, Roles: []string{"RESTAURANT_VENDOR"}}
	for _, status := range []OrderStatus{StatusAccepted, StatusPreparing, StatusReady} {
		current, _, err = f.service.RestaurantTransition(vendor, "supplier-food-"+string(status), current.ID, current.Revision, RestaurantTransitionRequest{Status: status})
		if err != nil {
			t.Fatal(err)
		}
	}
	dispatch := Actor{TenantID: f.actor.TenantID, Country: "IN", Subject: uuid.NewString(), Roles: []string{"DISPATCH"}}
	for _, status := range []OrderStatus{StatusRiderAssigned, StatusPickedUp, StatusDelivered} {
		current, _, err = f.service.DispatchTransition(dispatch, "supplier-delivery-"+string(status), current.ID, current.Revision, status)
		if err != nil {
			t.Fatal(err)
		}
	}
	scope := settlementsource.Scope{TenantID: f.actor.TenantID, Country: "IN", AccountID: foodOwnerOne, ApplicationRole: "VENDOR"}
	entry, proof := integrationfixture.CreditSupplier(t, ctx, pool, scope, "FOOD", current.ID, f.clock())
	if entry.CommissionMinor != frozen.CommissionMinor || entry.GrossMinor != f.cart.Subtotal.AmountMinor || proof.AmountMinor != frozen.NetMinor {
		t.Fatal("delivery fee/tax or new policy altered original payable", entry, proof)
	}
	var after []byte
	if err = pool.QueryRow(ctx, `SELECT authorized_terms->'Supplier' FROM food.place_intents WHERE id=$1`, current.ID).Scan(&after); err != nil || string(before) != string(after) {
		t.Fatal("original agreement changed", err)
	}
	tx, _ := pool.Begin(ctx)
	if _, err = tx.Exec(ctx, `SET LOCAL ROLE planext4u_admin_runtime`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `UPDATE configuration.supplier_settlement_policies SET snapshot='{}' WHERE id=$1`, frozen.Policy.ID); err == nil {
		t.Fatal("runtime rewrote purchased policy")
	}
	tx.Rollback(ctx)
	if _, _, err = f.points.ReverseDebit(wallet.Scope{TenantID: f.actor.TenantID, Country: "IN", CustomerID: f.actor.Subject}, "return-food-original-tender", current.walletDebitID, current.ID); err != nil {
		t.Fatal(err)
	}
	tx, _ = pool.Begin(ctx)
	defer tx.Rollback(ctx)
	if _, err = settlementsource.Validate(ctx, tx, scope, []settlementsource.Entry{entry}); !errors.Is(err, settlementsource.ErrIneligible) {
		t.Fatal("returned customer tender funded vendor cash", err)
	}
	tx.Rollback(ctx)
	t.Run("enabled-supplier-authority-preserves-hosted-expiry", func(t *testing.T) {
		next := newFoodPlaceFixture(t, pool)
		if _, er := pool.Exec(ctx, `INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'fixture',$1,$3)`, next.actor.Subject, next.actor.TenantID, next.clock()); er != nil {
			t.Fatal(er)
		}
		if _, er := pool.Exec(ctx, `INSERT INTO identity.identity_roles(identity_id,role,granted_at) VALUES($1,'CUSTOMER',$2)`, next.actor.Subject, next.clock()); er != nil {
			t.Fatal(er)
		}
		next.service.SetSupplierTermsAuthorizer(policyService)
		next.service.SetPayerResolver(func(context.Context, Actor) (pay.Payer, error) {
			next.advance(30 * time.Minute)
			return pay.Payer{Name: "Synthetic customer"}, nil
		})
		if _, _, er := next.service.CreateOrder(next.actor, next.key, next.request("RAZORPAY")); !errors.Is(er, ErrPlacementPending) {
			t.Fatal(er)
		}
		if next.provider.inits.Load() != 0 {
			t.Fatal("supplier consent dropped hosted expiry")
		}
		if _, er := next.service.RecoverPlaceIntents(ctx, 10); er != nil {
			t.Fatal(er)
		}
		next.assertMoney(t, 0, 0, 1000)
	})
}
