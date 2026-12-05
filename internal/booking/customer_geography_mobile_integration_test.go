//go:build integration

package booking

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/catalog"
	"github.com/yazhsab/planext4u-backend/internal/checkout"
	"github.com/yazhsab/planext4u-backend/internal/commerce"
	"github.com/yazhsab/planext4u-backend/internal/commercialgeo"
	"github.com/yazhsab/planext4u-backend/internal/gateway"
	"github.com/yazhsab/planext4u-backend/internal/identity"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/inventory"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/purchasetender"
	"github.com/yazhsab/planext4u-backend/internal/supplierterms"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
	"github.com/yazhsab/planext4u-backend/internal/walletcash"
)

type customerGeographyMobileFixture struct {
	root               *pgxpool.Pool
	booking            *bookingCreateFixture
	cash               *walletcash.Service
	handler            http.Handler
	token              string
	mint               func() (string, error)
	far, local, nation string
	secondSlot         string
}

// This fixture composes the same restricted PostgreSQL owners, handlers and
// current-session Gateway as the app. Only supplier/geographic inputs and the
// initial signed wallet funding are synthetic; no runtime balance is inserted.
func newCustomerGeographyMobileFixture(t *testing.T) *customerGeographyMobileFixture {
	t.Helper()
	ctx, root := integrationfixture.Database(t, "CUSTOMER_GEOGRAPHY_MOBILE_DATABASE_TEST_URL")
	f := newBookingCreateFixture(t, root)
	if err := f.service.ReleaseHold(f.scope, f.holdID); err != nil {
		t.Fatal(err)
	}
	now, clock := time.Now().UTC(), func() time.Time { return time.Now().UTC() }
	run := func(query string, args ...any) {
		t.Helper()
		if _, err := root.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	var vendor, category string
	if err := root.QueryRow(ctx, `UPDATE booking.offerings SET name='Chennai home repair',summary='Synthetic India geographic acceptance',provider_name='Verified fixture professional' WHERE id=$1 RETURNING provider_id::text,category_id::text`, f.offeringID).Scan(&vendor, &category); err != nil {
		t.Fatal(err)
	}
	supplier, auth, policy := integrationfixture.SupplierAuthority(t, ctx, root, clock, f.scope.TenantID, f.scope.CustomerID, vendor, "BOOKING")
	cap := int64(200)
	policy.ExpectedRevision, policy.Version = 1, "india-mobile-geography-v2"
	policy.TierRates = []supplierterms.TierRate{{Tier: "LOCAL_BASIC", CommissionBasisPoints: 1000, WalletRedemptionBasisPoints: &cap}}
	auth.ChangeID = uuid.NewString()
	integrationfixture.PublishSupplier(t, ctx, supplier, auth, policy)
	run(`INSERT INTO identity.participant_profiles(tenant_id,country,identity_id,roles,primary_role,status,revision,enrolled_at,status_changed_at,updated_at) VALUES($1,'IN',$2,ARRAY['RETAILER_OWNER'],'RETAILER_OWNER','ONLINE',1,$3,$3,$3)`, f.scope.TenantID, vendor, now)
	admin := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_runtime")
	geography, err := commercialgeo.NewService(admin, clock)
	if err != nil {
		t.Fatal(err)
	}
	var city string
	if err := root.QueryRow(ctx, `SELECT id::text FROM configuration.geography_nodes WHERE tenant_id=$1 AND kind='CITY'`, f.scope.TenantID).Scan(&city); err != nil {
		t.Fatal(err)
	}
	apply := func(action, target string, input any) {
		t.Helper()
		body, e := json.Marshal(input)
		if e != nil {
			t.Fatal(e)
		}
		if e = geography.Apply(ctx, commercialgeo.Authorization{ChangeID: uuid.NewString(), TenantID: f.scope.TenantID, Country: "IN", RequestedBy: auth.RequestedBy, ApprovedBy: auth.ApprovedBy, Reason: "Independent synthetic India mobile geographic evidence"}, action, target, body); e != nil {
			t.Fatal(e)
		}
	}
	apply(commercialgeo.SetVendorReach, vendor, commercialgeo.VendorReachInput{ExpectedRevision: 1, ApplicationRevision: 1, Tier: "LOCAL_BASIC", CityID: city, Coordinates: commercialgeo.Coordinates{}, EvidenceReference: "fixture:local-origin", ValidUntil: now.Add(time.Hour)})
	run(`UPDATE commerce.customer_addresses SET label='Home nearby',serviceable=true,is_default=true WHERE id=$1`, f.addressID)
	far := uuid.NewString()
	run(`INSERT INTO commerce.customer_addresses(id,tenant_id,country,customer_identity_id,label,line1,line2,postal_code,locality,revision,serviceable,is_default,created_at,updated_at) VALUES($1,$2,'IN',$3,'Office outside local radius','Synthetic far address','','600001','Chennai',1,true,false,$4,$4)`, far, f.scope.TenantID, f.scope.CustomerID, now)
	for _, entry := range []struct {
		id        string
		longitude int64
	}{{f.addressID, 0}, {far, 1000000}} {
		apply(commercialgeo.AttestDeliveryLocation, entry.id, commercialgeo.DeliveryLocationInput{CustomerID: f.scope.CustomerID, AddressRevision: 1, CityID: city, Coordinates: commercialgeo.Coordinates{Longitude: entry.longitude}, EvidenceReference: "fixture:saved-address-" + entry.id, ValidUntil: now.Add(time.Hour)})
	}
	secondSlot := uuid.NewString()
	run(`UPDATE booking.slots SET starts_at=$2,ends_at=$3,capacity=8 WHERE id=$1`, f.slotID, now.Add(72*time.Hour), now.Add(73*time.Hour))
	run(`INSERT INTO booking.slots(id,offering_id,provider_id,starts_at,ends_at,timezone,capacity,buffer_minutes,policy_version,provider_revision) VALUES($1,$2,$3,$4,$5,'Asia/Kolkata',8,15,'policy-v1',1)`, secondSlot, f.offeringID, vendor, now.Add(96*time.Hour), now.Add(97*time.Hour))
	paymentPool := integrationfixture.RuntimePool(t, ctx, root, "planext4u_payment_runtime")
	f.payments, err = payment.NewPostgresService(paymentPool, clock, map[payment.Method][]byte{payment.MethodRazorpay: f.secret}, map[payment.Method]payment.ProviderInitializer{payment.MethodRazorpay: f.provider})
	if err != nil {
		t.Fatal(err)
	}
	if err = f.payments.SetRecoveryCursorKey(bytes.Repeat([]byte{7}, 32)); err != nil {
		t.Fatal(err)
	}
	f.points, err = wallet.NewPostgresService(integrationfixture.RuntimePool(t, ctx, root, "planext4u_wallet_runtime"), clock, wallet.RewardPolicy{}, wallet.Program{})
	if err != nil {
		t.Fatal(err)
	}
	cash := integrationfixture.CashWallet(t, ctx, root, f.payments, clock)
	integrationfixture.FundCash(t, ctx, cash, walletcash.Scope{TenantID: f.scope.TenantID, Country: "IN", CustomerID: f.scope.CustomerID}, 500000, func(value payment.Payment) payment.Payment {
		f.capture(t, value)
		current, e := f.payments.Get(payment.Scope{TenantID: f.scope.TenantID, Country: "IN", CustomerID: f.scope.CustomerID}, value.ID)
		if e != nil {
			t.Fatal(e)
		}
		return current
	})
	f.service, err = NewPostgresService(integrationfixture.RuntimePool(t, ctx, root, "planext4u_booking_runtime"), f.payments, f.points, clock, []byte("booking-otp-test-key-32-bytes!!!"))
	if err != nil {
		t.Fatal(err)
	}
	f.service.SetSupplierTermsAuthorizer(supplier)
	f.service.SetMonetaryWallet(cash)
	if err = f.service.EnableVerifiedServiceLocation(ctx); err != nil {
		t.Fatal(err)
	}
	bookingHandler, err := NewHandler(f.service)
	if err != nil {
		t.Fatal(err)
	}
	insert := func(id, kind string, value any) {
		t.Helper()
		body, e := json.Marshal(value)
		if e != nil {
			t.Fatal(e)
		}
		run(`INSERT INTO catalog.items(id,tenant_id,country,kind,title,status,priority,version,published_at,updated_at) VALUES($1,$2,'IN',$3,$4,'PUBLISHED',1,1,$5,$5)`, id, f.scope.TenantID, kind, body, now)
	}
	insert(category, "CATEGORY", catalog.Category{ID: category, Name: "Home essentials"})
	local, nation, nationalVendor := uuid.NewString(), uuid.NewString(), uuid.NewString()
	run(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'fixture',$1,$3)`, nationalVendor, f.scope.TenantID, now)
	run(`INSERT INTO identity.identity_roles VALUES($1,'VENDOR',$2)`, nationalVendor, now)
	run(`INSERT INTO supply.vendor_applications(id,tenant_id,country,vendor_identity_id,revision,status,business_name,business_type,contact_name,verified,created_at,updated_at) VALUES($1,$2,'IN',$3,1,'APPROVED','Synthetic India-wide vendor','PRODUCT','Synthetic acceptance',true,$4,$4)`, uuid.NewString(), f.scope.TenantID, nationalVendor, now)
	apply(commercialgeo.SetVendorReach, nationalVendor, commercialgeo.VendorReachInput{ApplicationRevision: 1, Tier: "PAN_INDIA_DIAMOND", CityID: city, Coordinates: commercialgeo.Coordinates{}, EvidenceReference: "fixture:national-origin", ValidUntil: now.Add(time.Hour)})
	run(`INSERT INTO identity.participant_profiles(tenant_id,country,identity_id,roles,primary_role,status,revision,enrolled_at,status_changed_at,updated_at) VALUES($1,'IN',$2,ARRAY['RETAILER_OWNER'],'RETAILER_OWNER','ONLINE',1,$3,$3,$3)`, f.scope.TenantID, nationalVendor, now)
	for _, item := range []catalog.Item{
		{ID: local, VendorID: vendor, CategoryID: category, Name: "Local repair kit", Summary: "From a nearby approved vendor", Price: catalog.Money{AmountMinor: 10000, Currency: "INR"}, Available: true, SellerName: "Chennai fixture shop"},
		{ID: nation, VendorID: nationalVendor, CategoryID: category, Name: "India-wide repair kit", Summary: "From an approved national vendor", Price: catalog.Money{AmountMinor: 12000, Currency: "INR"}, Available: true, SellerName: "National fixture shop"},
	} {
		insert(item.ID, "ITEM", item)
	}
	collectionID := uuid.NewString()
	insert(collectionID, "SERVICE_COLLECTION", map[string]any{"document_id": collectionID, "collection_id": "local-services", "title": "Services near you", "items": []map[string]any{{"service_id": f.offeringID, "provider_id": vendor, "title": "Chennai home repair", "summary": "Synthetic approved local professional", "price": catalog.Money{AmountMinor: 50000, Currency: "INR"}, "price_display": "₹500.00", "trust": catalog.ServiceTrustSummary{}, "service_postal_codes": []string{"600001"}, "navigation_target": "/app/services/" + f.offeringID}}})
	catalogRepository, _ := catalog.NewPostgresRepository(integrationfixture.RuntimePool(t, ctx, root, "planext4u_catalog_runtime"))
	catalogService, err := catalog.NewService(catalogRepository, nil, time.Minute, clock)
	if err != nil {
		t.Fatal(err)
	}
	if err = catalogService.EnableGeographicDiscovery(ctx); err != nil {
		t.Fatal(err)
	}
	catalogHandler, err := catalog.NewHandler(catalogService)
	if err != nil {
		t.Fatal(err)
	}
	transactionPool := integrationfixture.RuntimePool(t, ctx, root, "planext4u_transaction_runtime")
	snapshots, _ := commerce.NewCatalogSnapshotProvider(transactionPool)
	carts, _ := commerce.NewPostgresService(transactionPool, snapshots, clock)
	cartHandler, _ := commerce.NewHandler(carts)
	stock, _ := inventory.NewPostgresService(transactionPool, clock)
	orders, _ := order.NewPostgresService(transactionPool, clock)
	store, _ := checkout.NewPostgresStore(transactionPool, clock)
	configuration, _ := checkout.NewPostgresConfigurationProvider(transactionPool)
	terms, _ := checkout.NewPostgresCommercialTermsResolver(transactionPool)
	run(`INSERT INTO commerce.pricing_policies VALUES($1,$2,'IN','fixture-mobile-pricing',0,'INCLUSIVE',0,1800,100,'HYBRID_PAYMENT',300,300,true,$3,$4)`, uuid.NewString(), f.scope.TenantID, now, auth.ApprovedBy)
	run(`INSERT INTO commerce.postal_zones VALUES($1,$2,'IN','600001','Chennai',true,1,$3,$4)`, uuid.NewString(), f.scope.TenantID, now, auth.ApprovedBy)
	checkoutService, err := checkout.NewDynamicPersistentService(checkout.Dependencies{Cart: carts, Inventory: stock, Wallet: f.points, Payment: f.payments, Orders: orders, CommercialTerms: terms}, configuration, store, clock)
	if err != nil {
		t.Fatal(err)
	}
	checkoutHandler, err := checkout.NewHandler(checkoutService)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("/v1/services", bookingHandler)
	mux.Handle("/v1/services/", bookingHandler)
	mux.Handle("/v1/service-bookings", bookingHandler)
	mux.Handle("/v1/service-bookings/", bookingHandler)
	mux.Handle("/v1/service-slot-holds", bookingHandler)
	mux.Handle("/v1/service-slot-holds/", bookingHandler)
	mux.Handle("/v1/home", catalogHandler)
	mux.Handle("/v1/catalog/", catalogHandler)
	mux.Handle("/v1/cart", cartHandler)
	mux.Handle("/v1/cart/", cartHandler)
	mux.Handle("/", checkoutHandler)
	identityRepository, err := identity.NewPostgresRepository(integrationfixture.RuntimePool(t, ctx, root, "planext4u_identity_runtime"))
	if err != nil {
		t.Fatal(err)
	}
	sessions, err := identity.NewSessionAuthority(identityRepository, f.scope.TenantID, []string{"IN"})
	if err != nil {
		t.Fatal(err)
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	issuer, err := identity.NewJWTIssuer(identity.JWTIssuerConfig{Issuer: "https://synthetic-india-mobile.example", Audience: "synthetic-customer", KeyID: "mobile-geography", Key: key, AccessTTL: 15 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := gateway.NewJWTVerifier(gateway.JWTVerifierConfig{Issuer: "https://synthetic-india-mobile.example", Audience: "synthetic-customer", Keys: map[string]*rsa.PublicKey{"mobile-geography": &key.PublicKey}})
	if err != nil {
		t.Fatal(err)
	}
	session := uuid.NewString()
	run(`INSERT INTO identity.profiles(identity_id,updated_at) VALUES($1,$2) ON CONFLICT DO NOTHING`, f.scope.CustomerID, now)
	run(`INSERT INTO identity.sessions(id,identity_id,tenant_id,country,device_id,device_reference,refresh_expires_at,authenticated_at,last_seen_at) VALUES($1,$2,$3,'IN','native-geography-device',$2,$4,$5,$5)`, session, f.scope.CustomerID, f.scope.TenantID, now.Add(time.Hour), now)
	mint := func() (string, error) {
		token, _, e := issuer.Issue(identity.Principal{Subject: f.scope.CustomerID, Session: session, TenantID: f.scope.TenantID, Country: "IN", Roles: []identity.Role{identity.RoleCustomer}, AuthTime: now})
		return token, e
	}
	token, err := mint()
	if err != nil {
		t.Fatal(err)
	}
	cfg := gateway.DefaultConfig(nil)
	cfg.RequireCurrentSession, cfg.SessionAuthority, cfg.UpstreamHandler = true, sessions, mux
	handler, err := gateway.NewHandler(cfg, verifier, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return &customerGeographyMobileFixture{root: root, booking: f, cash: cash, handler: handler, token: token, mint: mint, far: far, local: local, nation: nation, secondSlot: secondSlot}
}

func (f *customerGeographyMobileFixture) request(t *testing.T, method, path string, body any, status int, revision ...int64) *httptest.ResponseRecorder {
	t.Helper()
	var data []byte
	if body != nil {
		var err error
		data, err = json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
	}
	r := httptest.NewRequest(method, path, bytes.NewReader(data))
	r.Header.Set("Authorization", "Bearer "+f.token)
	r.Header.Set("Idempotency-Key", "native-geography-"+uuid.NewString())
	if len(revision) != 0 {
		r.Header.Set("If-Match", `"`+strconv.FormatInt(revision[0], 10)+`"`)
	}
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	if w.Code != status {
		t.Fatalf("%s %s returned %d, want %d: %s", method, path, w.Code, status, w.Body)
	}
	return w
}

func TestPostgresCustomerGeographyMobileWorkflow(t *testing.T) {
	f := newCustomerGeographyMobileFixture(t)
	for _, path := range []string{"/v1/addresses", "/v1/delivery-slots", "/v1/wallet/experience", "/v1/payments/recovery?limit=50", "/v1/catalog/locations", "/v1/services/locations", "/v1/service-bookings"} {
		f.request(t, http.MethodGet, path, nil, 200)
	}
	for _, address := range []string{f.booking.addressID, f.far} {
		response := f.request(t, http.MethodGet, "/v1/home?postal_code=600001&viewer_address_id="+address, nil, 200)
		if strings.Contains(response.Body.String(), f.local) != (address == f.booking.addressID) || !strings.Contains(response.Body.String(), f.nation) {
			t.Fatal("Home did not honor the exact saved location")
		}
		response = f.request(t, http.MethodGet, "/v1/services?postal_code=600001&viewer_address_id="+address, nil, 200)
		if strings.Contains(response.Body.String(), f.booking.offeringID) != (address == f.booking.addressID) {
			t.Fatal("Services did not independently enforce the Home location")
		}
	}
	var hold SlotHold
	response := f.request(t, http.MethodPost, "/v1/service-slot-holds", map[string]any{"slot_id": f.booking.slotID, "postal_code": "600001", "viewer_address_id": f.booking.addressID}, 201)
	if err := json.Unmarshal(response.Body.Bytes(), &hold); err != nil || hold.PriceQuote == nil || !hold.TenderReviewAvailable {
		t.Fatal("Native appointment did not expose the reviewed payment contract", err)
	}
	f.request(t, http.MethodPost, "/v1/service-slot-holds/"+hold.ID+"/tender-quote", purchasetender.QuoteRequest{WalletPoints: 11}, 409)
	var quote purchasetender.Quote
	response = f.request(t, http.MethodPost, "/v1/service-slot-holds/"+hold.ID+"/tender-quote", purchasetender.QuoteRequest{CashWalletMinor: 50000}, 200)
	if err := json.Unmarshal(response.Body.Bytes(), &quote); err != nil {
		t.Fatal(err)
	}
	if quote.SourceRevision < 1 || quote.Gross.AmountMinor != 50000 || quote.CashWalletApplied.AmountMinor != 50000 || quote.ExternalDue.AmountMinor != 0 || !quote.ExpiresAt.Equal(hold.ExpiresAt.Truncate(time.Microsecond)) {
		t.Fatal("Reviewed native tender must match the exact held amount and expiry", quote, hold.ExpiresAt)
	}
	var created Booking
	response = f.request(t, http.MethodPost, "/v1/service-bookings", CreateBookingRequest{HoldID: hold.ID, AddressID: f.booking.addressID, PaymentMethod: quote.PaymentMethod, HoldQuoteFingerprint: hold.PriceQuote.Fingerprint, CashWalletMinor: 50000, TenderFingerprint: quote.Fingerprint}, 201)
	if err := json.Unmarshal(response.Body.Bytes(), &created); err != nil || created.Status != StatusRequested || created.ServiceAddress == nil || created.ServiceAddress.AddressID != f.booking.addressID {
		t.Fatal("Reviewed native booking failed", created.Status, err)
	}
	response = f.request(t, http.MethodPost, "/v1/service-slot-holds", map[string]any{"slot_id": f.secondSlot, "postal_code": "600001", "viewer_address_id": f.booking.addressID}, 201)
	var secondHold SlotHold
	if err := json.Unmarshal(response.Body.Bytes(), &secondHold); err != nil {
		t.Fatal(err)
	}
	response = f.request(t, http.MethodPost, "/v1/service-bookings/"+created.ID+"/reschedule", RescheduleRequest{HoldID: secondHold.ID, Reason: "Customer approved another India appointment"}, 200, created.Revision)
	var updated Booking
	if err := json.Unmarshal(response.Body.Bytes(), &updated); err != nil || updated.Slot.ID != f.secondSlot || updated.ServiceAddress == nil || updated.ServiceAddress.AddressID != created.ServiceAddress.AddressID || updated.RescheduleCount != 1 {
		t.Fatal("Rescheduling changed the original destination", err)
	}
	account, err := f.cash.Account(t.Context(), walletcash.Scope{TenantID: f.booking.scope.TenantID, Country: "IN", CustomerID: f.booking.scope.CustomerID})
	if err != nil || account.BalanceMinor != 450000 || f.booking.provider.inits.Load() != 1 {
		t.Fatal("Geographic booking changed money twice", account.BalanceMinor, f.booking.provider.inits.Load(), err)
	}
}

func TestPostgresCustomerGeographyNativeEmulators(t *testing.T) {
	runner := os.Getenv("P4U_CUSTOMER_GEOGRAPHY_NATIVE_RUNNER")
	if runner == "" {
		t.Skip("Requires the explicit Android and iOS native runner; not a native acceptance result.")
	}
	if !filepath.IsAbs(runner) {
		t.Fatal("Native runner must be an absolute path")
	}
	f := newCustomerGeographyMobileFixture(t)
	paths := map[string]string{"android": "/fixture/" + uuid.NewString(), "ios": "/fixture/" + uuid.NewString()}
	var mu sync.Mutex
	used := map[string]bool{}
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for platform, path := range paths {
			if r.URL.Path != path || r.Method != http.MethodGet {
				continue
			}
			mu.Lock()
			already := used[platform]
			used[platform] = true
			mu.Unlock()
			if already {
				http.NotFound(w, r)
				return
			}
			endpoint, err := url.Parse(server.URL)
			if err != nil {
				panic(err)
			}
			if platform == "android" {
				endpoint.Host = "10.0.2.2:" + endpoint.Port()
			}
			token, err := f.mint()
			if err != nil {
				http.Error(w, "Synthetic credential issuance unavailable", http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			_ = json.NewEncoder(w).Encode(map[string]any{"endpoint": endpoint.String(), "token": token, "country": "IN", "currency": "INR", "near": f.booking.addressID, "far": f.far, "local_item": f.local, "national_item": f.nation, "service": f.booking.offeringID, "slot": f.booking.slotID, "second_slot": f.secondSlot, "service_price_minor": 50000})
			return
		}
		f.handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	settings, err := json.Marshal(map[string]any{"url": server.URL, "bootstrap_paths": paths})
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "bootstrap.json")
	if err = os.WriteFile(file, settings, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 18*time.Minute)
	defer cancel()
	command := exec.CommandContext(ctx, runner)
	command.Env = append(os.Environ(), "P4U_CUSTOMER_GEOGRAPHY_FIXTURE="+file)
	command.Stdout, command.Stderr = os.Stdout, os.Stderr
	if err = command.Run(); err != nil {
		t.Fatal("Both native journeys must complete successfully", err)
	}
	var bookings, questions, changed, wrongAddress int
	err = f.root.QueryRow(ctx, `SELECT (SELECT count(*) FROM booking.bookings WHERE tenant_id=$1),(SELECT count(*) FROM catalog.customer_questions WHERE tenant_id=$1),(SELECT count(*) FROM booking.bookings WHERE tenant_id=$1 AND reschedule_count=1),(SELECT count(*) FROM booking.bookings WHERE tenant_id=$1 AND service_address->>'address_id' IS DISTINCT FROM $2::text)`, f.booking.scope.TenantID, f.booking.addressID).Scan(&bookings, &questions, &changed, &wrongAddress)
	if err != nil || bookings != 4 || questions != 4 || changed != 4 || wrongAddress != 0 || f.booking.provider.inits.Load() != 1 {
		t.Fatal("Native journeys did not preserve exact geographic/financial effects", bookings, questions, changed, wrongAddress, f.booking.provider.inits.Load(), err)
	}
	account, err := f.cash.Account(ctx, walletcash.Scope{TenantID: f.booking.scope.TenantID, Country: "IN", CustomerID: f.booking.scope.CustomerID})
	if err != nil || account.BalanceMinor != 300000 || account.RequiresReconciliation {
		t.Fatal("Four native bookings did not conserve their original funded wallet", account.BalanceMinor, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !used["android"] || !used["ios"] {
		t.Fatal("Both isolated native clients must fetch their one-use bootstrap")
	}
}
