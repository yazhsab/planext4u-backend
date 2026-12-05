//go:build integration

package food

import (
	"context"
	"crypto/hmac"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/commercialgeo"
	"github.com/yazhsab/planext4u-backend/internal/franchise"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/organization"
	pay "github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/purchasetender"
	"github.com/yazhsab/planext4u-backend/internal/settlementsource"
	"github.com/yazhsab/planext4u-backend/internal/supplierterms"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
	"github.com/yazhsab/planext4u-backend/internal/walletcash"
)

func TestPostgresFoodNigeriaTenderUsesActualNGNPaystackAndScopedLedgers(t *testing.T) {
	ctx, pool := integrationfixture.Database(t, "FOOD_CASH_NG_TENDER_DATABASE_TEST_URL")
	now := time.Now().UTC().Truncate(time.Microsecond)
	clock := func() time.Time { return now }
	tenant, customer, vendor := uuid.NewString(), uuid.NewString(), uuid.NewString()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	for i, id := range []string{customer, vendor} {
		exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'fixture',$1,$3)`, id, tenant, now)
		exec(`INSERT INTO identity.identity_roles(identity_id,role,granted_at) VALUES($1,$2,$3)`, id, []string{"CUSTOMER", "VENDOR"}[i], now)
	}
	exec(`INSERT INTO supply.vendor_applications(id,tenant_id,country,vendor_identity_id,revision,status,business_name,business_type,contact_name,verified,created_at,updated_at) VALUES($1,$2,'NG',$3,1,'APPROVED','Synthetic NG kitchen','FOOD','Fixture',true,$4,$4)`, uuid.NewString(), tenant, vendor, now)
	org, err := organization.NewService(pool, clock)
	if err != nil {
		t.Fatal(err)
	}
	auth := organization.Authorization{TenantID: tenant, Country: "NG", RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Synthetic NG supplier scope acceptance", GlobalAuthority: true}
	hq, country, state, city := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	for _, v := range []organization.GeographyInput{{ID: hq, Kind: "HQ", Name: "Fixture HQ"}, {ID: country, Kind: "COUNTRY", ParentID: hq, Code: "NG", Name: "Nigeria fixture"}, {ID: state, Kind: "STATE", ParentID: country, Code: "LAGOS", Name: "Fixture state", ZoneCode: "WEST"}, {ID: city, Kind: "CITY", ParentID: state, Code: "NGCITY", Name: "Fixture city", PostalCodes: []string{"100001"}}} {
		auth.ChangeID = uuid.NewString()
		raw, _ := json.Marshal(v)
		if err = org.Apply(ctx, auth, organization.CreateGeography, v.ID, raw); err != nil {
			t.Fatal(err)
		}
	}
	geo, err := commercialgeo.NewService(pool, clock)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(commercialgeo.VendorReachInput{ApplicationRevision: 1, Tier: "PAN_INDIA_DIAMOND", CityID: city, EvidenceReference: "fixture:synthetic-ng-origin", ValidUntil: now.Add(48 * time.Hour)})
	if err = geo.Apply(ctx, commercialgeo.Authorization{ChangeID: uuid.NewString(), TenantID: tenant, Country: "NG", RequestedBy: auth.RequestedBy, ApprovedBy: auth.ApprovedBy, Reason: auth.Reason}, commercialgeo.SetVendorReach, vendor, raw); err != nil {
		t.Fatal(err)
	}
	terms, err := supplierterms.NewService(pool, clock)
	if err != nil {
		t.Fatal(err)
	}
	rate := int64(4000)
	integrationfixture.PublishSupplier(t, ctx, terms, supplierterms.Authorization{ChangeID: uuid.NewString(), TenantID: tenant, Country: "NG", RequestedBy: auth.RequestedBy, ApprovedBy: auth.ApprovedBy, Reason: auth.Reason}, supplierterms.PolicyInput{Version: "ng-food-v1", SourceKind: "FOOD", Currency: "NGN", GrossBasis: "ITEM_SUBTOTAL", TaxTreatment: supplierterms.NoSupplierWithholding, Active: true, TierRates: []supplierterms.TierRate{{Tier: "PAN_INDIA_DIAMOND", CommissionBasisPoints: 1000, WalletRedemptionBasisPoints: &rate}}})
	restaurant, menu := uuid.NewString(), uuid.NewString()
	exec(`INSERT INTO food.restaurants(id,tenant_id,country,owner_identity_id,name,cuisine,postal_codes,rating,verified,open,accept_until_minute,preparation_minutes,delivery_fee_minor,minimum_order_minor,currency,updated_at) VALUES($1,$2,'NG',$3,'Synthetic NG Kitchen',ARRAY['Fixture'],ARRAY['100001'],4.8,true,true,1440,20,2000,10000,'NGN',$4)`, restaurant, tenant, vendor, now)
	exec(`INSERT INTO food.menu_items(id,restaurant_id,name,description,category,vegetarian,base_price_minor,currency,available,image_asset_id) VALUES($1,$2,'Fixture meal','Synthetic NG fixture meal','Meals',true,10000,'NGN',true,$3)`, menu, restaurant, uuid.NewString())
	exec(`INSERT INTO food.policies(tenant_id,country,version,cart_ttl_seconds,acceptance_ttl_seconds,tax_basis_points,wallet_point_value_minor,updated_at) VALUES($1,'NG','ng-pricing-v1',1200,180,500,100,$2)`, tenant, now)
	secret := []byte("synthetic-ng-food-webhook-secret-32")
	payments, err := pay.NewPostgresService(integrationfixture.RuntimePool(t, ctx, pool, "planext4u_payment_runtime"), clock, map[pay.Method][]byte{pay.MethodPaystack: secret}, map[pay.Method]pay.ProviderInitializer{pay.MethodPaystack: foodNGProvider{}})
	if err != nil {
		t.Fatal(err)
	}
	var captures atomic.Int64
	capture := func(v pay.Payment) pay.Payment {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"event": "charge.success", "data": map[string]any{"id": 100000 + captures.Add(1), "reference": v.ProviderReference, "status": "success", "amount": v.Amount.AmountMinor, "currency": v.Amount.Currency, "metadata": map[string]string{"planext4u_payment_id": v.ID}}})
		mac := hmac.New(sha512.New, secret)
		mac.Write(body)
		out, _, e := payments.HandleProviderWebhook(pay.MethodPaystack, hex.EncodeToString(mac.Sum(nil)), "ng-food-capture-"+v.ID, body)
		if e != nil {
			t.Fatal(e)
		}
		return out
	}
	points, err := wallet.NewPostgresService(integrationfixture.RuntimePool(t, ctx, pool, "planext4u_wallet_runtime"), clock, wallet.RewardPolicy{}, wallet.Program{})
	if err != nil {
		t.Fatal(err)
	}
	pointScope := wallet.Scope{TenantID: tenant, Country: "NG", CustomerID: customer}
	if _, _, err = points.Credit(pointScope, "synthetic-ng-points-credit", "FIXTURE", "synthetic-ng-food-points", 1000, now.Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	cash := integrationfixture.CashWallet(t, ctx, pool, payments, clock)
	cashScope := walletcash.Scope{TenantID: tenant, Country: "NG", CustomerID: customer}
	integrationfixture.FundCash(t, ctx, cash, cashScope, 40000, capture)
	s, err := NewPostgresService(integrationfixture.RuntimePool(t, ctx, pool, "planext4u_food_runtime"), payments, points, clock)
	if err != nil {
		t.Fatal(err)
	}
	s.SetSupplierTermsAuthorizer(terms)
	s.SetMonetaryWallet(cash)
	s.SetPayerResolver(func(context.Context, Actor) (pay.Payer, error) {
		return pay.Payer{Email: "synthetic-ng-food@example.test"}, nil
	})
	actor := Actor{TenantID: tenant, Country: "NG", Subject: customer, Roles: []string{"CUSTOMER"}}
	cart, _, err := s.SetCart(actor, "ng-reviewed-food-cart", CartRequest{RestaurantID: restaurant, PostalCode: "100001", Lines: []CartLineRequest{{MenuItemID: menu, Quantity: 2}}})
	if err != nil {
		t.Fatal(err)
	}
	q, err := s.TenderQuote(actor, cart.ID, purchasetender.QuoteRequest{WalletPoints: 50, CashWalletMinor: 8000})
	if err != nil || q.Gross.AmountMinor != 23000 || q.PaymentMethod != pay.MethodPaystack || q.ExternalDue.AmountMinor != 10000 {
		t.Fatal(q, err)
	}
	wrong := actor
	wrong.Country = "IN"
	if _, err = s.TenderQuote(wrong, cart.ID, purchasetender.QuoteRequest{}); !errors.Is(err, ErrForbidden) {
		t.Fatal("country mismatch read scoped cart", err)
	}
	wrong = actor
	wrong.TenantID = uuid.NewString()
	if _, err = s.TenderQuote(wrong, cart.ID, purchasetender.QuoteRequest{}); !errors.Is(err, ErrForbidden) {
		t.Fatal("tenant mismatch read scoped cart", err)
	}
	req := CreateOrderRequest{CartID: cart.ID, PaymentMethod: string(q.PaymentMethod), CartRevision: q.SourceRevision, WalletPoints: q.WalletPoints, CashWalletMinor: q.CashWalletApplied.AmountMinor, TenderFingerprint: q.Fingerprint}
	invalid := req
	invalid.PaymentMethod = "RAZORPAY"
	if _, _, err = s.CreateOrder(actor, "ng-wrong-provider-command", invalid); !errors.Is(err, purchasetender.ErrInvalid) {
		t.Fatal("NG remainder silently used INR provider", err)
	}
	current, _, err := s.CreateOrder(actor, "ng-reviewed-food-command", req)
	if err != nil {
		t.Fatal(err)
	}
	payment, err := payments.Get(pay.Scope{TenantID: tenant, Country: "NG", CustomerID: customer}, current.Payment.Reference)
	if err != nil || payment.Amount != (pay.Money{AmountMinor: 10000, Currency: "NGN"}) || payment.Method != pay.MethodPaystack {
		t.Fatal(payment, err)
	}
	if err = s.ApplyProviderOutcome(ctx, capture(payment)); err != nil {
		t.Fatal(err)
	}
	current, err = s.Order(actor, current.ID)
	if err != nil {
		t.Fatal(err)
	}
	merchant := Actor{TenantID: tenant, Country: "NG", Subject: vendor, Roles: []string{"RESTAURANT_VENDOR"}}
	for _, status := range []OrderStatus{StatusAccepted, StatusPreparing, StatusReady} {
		current, _, err = s.RestaurantTransition(merchant, "synthetic-ng-food-transition-"+string(status), current.ID, current.Revision, RestaurantTransitionRequest{Status: status})
		if err != nil {
			t.Fatal(err)
		}
	}
	dispatch := Actor{TenantID: tenant, Country: "NG", Subject: uuid.NewString(), Roles: []string{"DISPATCH"}}
	for _, status := range []OrderStatus{StatusRiderAssigned, StatusPickedUp, StatusDelivered} {
		current, _, err = s.DispatchTransition(dispatch, "ng-deliver-"+string(status), current.ID, current.Revision, status)
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, role := range []string{"planext4u_admin_runtime", "planext4u_fulfillment_runtime"} {
		tx, e := pool.Begin(ctx)
		if e != nil {
			t.Fatal(e)
		}
		if _, e = tx.Exec(ctx, "SET LOCAL ROLE "+role); e != nil {
			t.Fatal(e)
		}
		fact, e := franchise.ValidateEarnedSource(ctx, tx, tenant, "NG", "FOOD", current.ID)
		tx.Rollback(ctx)
		if e != nil || fact.RevenueMinor != 23000 || fact.Currency != "NGN" {
			t.Fatal("NG original gross not conserved", fact, e)
		}
	}
	entry, proof := integrationfixture.CreditSupplier(t, ctx, pool, settlementsource.Scope{TenantID: tenant, Country: "NG", AccountID: vendor, ApplicationRole: "VENDOR"}, "FOOD", current.ID, now)
	if entry.GrossMinor != 20000 || proof.AmountMinor != 18000 || entry.Currency != "NGN" {
		t.Fatal("NG fee/tax became vendor money", entry, proof)
	}
	a, err := cash.Account(ctx, cashScope)
	if err != nil || a.AvailableMinor != 32000 {
		t.Fatal(a, err)
	}
	p, err := points.Account(pointScope)
	if err != nil || p.Balance != 950 {
		t.Fatal(p, err)
	}
}

type foodNGProvider struct{}

func (foodNGProvider) Initialize(_ context.Context, in pay.ProviderInitialization) (pay.ProviderSession, error) {
	ref := "ng_food_" + in.PaymentID
	return pay.ProviderSession{ProviderReference: ref, ClientHandoff: pay.ClientHandoff{Type: "PAYSTACK_CHECKOUT", PublicKey: "pk_test_food_ng", AccessCode: "access_food_" + in.PaymentID, AuthorizationURL: "https://checkout.paystack.com/" + ref}}, nil
}
