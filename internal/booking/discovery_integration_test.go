//go:build integration

package booking

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/commercialgeo"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/payment"
)

func TestPostgresBookingVerifiedServiceLocation(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "BOOKING_SERVICE_LOCATION_DATABASE_TEST_URL")
	f := newBookingCreateFixture(t, root)
	var providerID string
	if err := root.QueryRow(ctx, `SELECT provider_id::text FROM booking.offerings WHERE id=$1`, f.offeringID).Scan(&providerID); err != nil {
		t.Fatal(err)
	}
	integrationfixture.SupplierAuthority(t, ctx, root, f.clock, f.scope.TenantID, f.scope.CustomerID, providerID, "BOOKING")
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := root.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO identity.participant_profiles(tenant_id,country,identity_id,roles,primary_role,status,revision,enrolled_at,status_changed_at,updated_at) VALUES($1,'IN',$2,ARRAY['RETAILER_OWNER'],'RETAILER_OWNER','ONLINE',1,$3,$3,$3)`, f.scope.TenantID, providerID, f.clock())
	var cityID string
	if err := root.QueryRow(ctx, `SELECT id::text FROM configuration.geography_nodes WHERE tenant_id=$1 AND kind='CITY'`, f.scope.TenantID).Scan(&cityID); err != nil {
		t.Fatal(err)
	}
	admin := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_runtime")
	geo, err := commercialgeo.NewService(admin, f.clock)
	if err != nil {
		t.Fatal(err)
	}
	authorization := commercialgeo.Authorization{TenantID: f.scope.TenantID, Country: f.scope.Country, RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Independent synthetic service location review"}
	apply := func(action, target string, input any) {
		t.Helper()
		authorization.ChangeID = uuid.NewString()
		raw, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		if err := geo.Apply(ctx, authorization, action, target, raw); err != nil {
			t.Fatal(action, err)
		}
	}
	reach := commercialgeo.VendorReachInput{ExpectedRevision: 1, ApplicationRevision: 1, Tier: "LOCAL_BASIC", CityID: cityID, Coordinates: commercialgeo.Coordinates{}, EvidenceReference: "synthetic-service-origin", ValidUntil: f.clock().Add(time.Hour)}
	apply(commercialgeo.SetVendorReach, providerID, reach)
	attest := func(address string, longitude int64) {
		t.Helper()
		apply(commercialgeo.AttestDeliveryLocation, address, commercialgeo.DeliveryLocationInput{CustomerID: f.scope.CustomerID, AddressRevision: 1, CityID: cityID, Coordinates: commercialgeo.Coordinates{Longitude: longitude}, EvidenceReference: "synthetic-service-address", ValidUntil: f.clock().Add(time.Hour)})
	}
	exec(`UPDATE commerce.customer_addresses SET serviceable=true WHERE id=$1`, f.addressID)
	attest(f.addressID, 0)
	other, far := uuid.NewString(), uuid.NewString()
	for _, id := range []string{other, far} {
		exec(`INSERT INTO commerce.customer_addresses(id,tenant_id,country,customer_identity_id,label,line1,line2,postal_code,locality,revision,serviceable,created_at,updated_at) VALUES($1,$2,'IN',$3,'Second location','43 Service Lane','','600001','Chennai',1,true,$4,$4)`, id, f.scope.TenantID, f.scope.CustomerID, f.clock())
	}
	attest(other, 100)
	attest(far, 40000)

	owner := integrationfixture.RuntimePool(t, ctx, root, "planext4u_booking_runtime")
	payments := integrationfixture.RuntimePool(t, ctx, root, "planext4u_payment_runtime")
	f.payments, err = payment.NewPostgresService(payments, f.clock, map[payment.Method][]byte{payment.MethodRazorpay: f.secret}, map[payment.Method]payment.ProviderInitializer{payment.MethodRazorpay: f.provider})
	if err != nil {
		t.Fatal(err)
	}
	f.service, err = NewPostgresService(owner, f.payments, f.points, f.clock, []byte("booking-otp-test-key-32-bytes!!!"))
	if err != nil {
		t.Fatal(err)
	}
	f.service.SetPayerResolver(func(context.Context, Scope) (payment.Payer, error) {
		return payment.Payer{Email: "synthetic-booking@example.test"}, nil
	})
	disabled, err := f.service.ServiceLocations(ctx, f.scope, "")
	if err != nil || disabled.Required || len(disabled.Items) != 0 {
		t.Fatal("disabled location mode", disabled, err)
	}
	if err := f.service.EnableVerifiedServiceLocation(ctx); err != nil {
		t.Fatal(err)
	}
	api, err := NewHandler(f.service)
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, path, subject, key string, body any, status int) *httptest.ResponseRecorder {
		t.Helper()
		var payload string
		if body != nil {
			raw, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			payload = string(raw)
		}
		req := httptest.NewRequest(method, path, strings.NewReader(payload)).WithContext(ctx)
		req.Header.Set("X-Planext4u-Tenant", f.scope.TenantID)
		req.Header.Set("X-Planext4u-Country", f.scope.Country)
		req.Header.Set("X-Planext4u-Subject", subject)
		req.Header.Set("X-Planext4u-Roles", "CUSTOMER")
		req.Header.Set("Idempotency-Key", key)
		result := httptest.NewRecorder()
		api.ServeHTTP(result, req)
		if result.Code != status || result.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s %s got %d, want %d: %s", method, path, result.Code, status, result.Body)
		}
		return result
	}
	get := func(path string, status int) string {
		return request(http.MethodGet, path, f.scope.CustomerID, "", nil, status).Body.String()
	}
	locations := get("/v1/services/locations", 200)
	if !strings.Contains(locations, `"required":true`) || !strings.Contains(locations, f.addressID) ||
		!strings.Contains(locations, `"postal_code":"600001"`) || strings.Contains(locations, "Service Lane") || strings.Contains(locations, "latitude") {
		t.Fatal("location options omitted scope or exposed private address fields", locations)
	}
	get("/v1/services/locations?cursor=invalid", 422)
	list := "/v1/services?postal_code=600001"
	detail := "/v1/services/" + f.offeringID + "?postal_code=600001"
	slots := "/v1/services/" + f.offeringID + "/slots?viewer_address_id="
	get(list, 422)
	get(list+"&viewer_address_id="+uuid.NewString(), 422)
	request(http.MethodGet, list+"&viewer_address_id="+f.addressID, uuid.NewString(), "", nil, 422)
	get("/v1/services?postal_code=600002&viewer_address_id="+f.addressID, 422)
	if got := get(list+"&viewer_address_id="+far, 200); !strings.Contains(got, `"items":[]`) {
		t.Fatal("out-of-radius service leaked into list", got)
	}
	get(detail+"&viewer_address_id="+far, 404)
	get(slots+far, 404)
	if !strings.Contains(get(list+"&viewer_address_id="+f.addressID, 200), f.offeringID) ||
		!strings.Contains(get(detail+"&viewer_address_id="+f.addressID, 200), f.offeringID) ||
		!strings.Contains(get(slots+f.addressID, 200), f.slotID) {
		t.Fatal("eligible service was absent")
	}
	if _, _, err := f.service.Create(ctx, f.scope, f.key, f.request(payment.MethodRazorpay)); err != ErrAddressRequired {
		t.Fatal("pre-existing unverified hold authorized purchase", err)
	}
	if err := f.service.ReleaseHold(f.scope, f.holdID); err != nil {
		t.Fatal(err)
	}
	blocker, err := root.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Rollback(ctx)
	if _, err = blocker.Exec(ctx, `SELECT 1 FROM booking.slots WHERE id=$1 FOR UPDATE`, f.slotID); err != nil {
		t.Fatal(err)
	}
	type contender struct {
		hold SlotHold
		err  error
	}
	outcomes := make(chan contender, 2)
	for _, key := range []string{"verified-capacity-attempt-1", "verified-capacity-attempt-2"} {
		go func() {
			hold, _, err := f.service.HoldAt(ctx, f.scope, key, f.slotID, "600001", f.addressID)
			outcomes <- contender{hold, err}
		}()
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		var waiters int
		err = root.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database()
			AND wait_event_type='Lock' AND query LIKE '%FOR UPDATE OF s FOR SHARE OF o,z%'`).Scan(&waiters)
		if err != nil {
			t.Fatal(err)
		}
		if waiters == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("both slot contenders did not reach the lock", waiters)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err = blocker.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var winningHold string
	for range 2 {
		result := <-outcomes
		if result.err == nil {
			if winningHold != "" {
				t.Fatal("both requests reserved the last slot")
			}
			winningHold = result.hold.ID
		} else if !errors.Is(result.err, ErrSlotUnavailable) {
			t.Fatal("unexpected contention result", result.err)
		}
	}
	if winningHold == "" {
		t.Fatal("neither contender reserved the available slot")
	}
	if err = f.service.ReleaseHold(f.scope, winningHold); err != nil {
		t.Fatal(err)
	}
	holdInput := map[string]string{"postal_code": "600001", "slot_id": f.slotID, "viewer_address_id": far}
	holdPath, holdKey := "/v1/service-slot-holds", "verified-service-hold-0001"
	request(http.MethodPost, holdPath, f.scope.CustomerID, holdKey, holdInput, 404)
	holdInput["viewer_address_id"] = f.addressID
	first := request(http.MethodPost, holdPath, f.scope.CustomerID, holdKey, holdInput, 201)
	replay := request(http.MethodPost, holdPath, f.scope.CustomerID, holdKey, holdInput, 201)
	if replay.Body.String() != first.Body.String() || replay.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatal("verified hold did not replay")
	}
	var hold SlotHold
	if err := json.Unmarshal(first.Body.Bytes(), &hold); err != nil || hold.PriceQuote == nil {
		t.Fatal("hold response", err)
	}
	purchase := CreateBookingRequest{HoldID: hold.ID, AddressID: other, PaymentMethod: payment.MethodRazorpay, HoldQuoteFingerprint: hold.PriceQuote.Fingerprint}
	request(http.MethodPost, "/v1/service-bookings", f.scope.CustomerID, f.key, purchase, 422)
	purchase.AddressID = f.addressID
	apply(commercialgeo.RevokeVendorReach, providerID, commercialgeo.RevokeInput{ExpectedRevision: 2})
	request(http.MethodPost, "/v1/service-bookings", f.scope.CustomerID, f.key, purchase, 404)
	f.assertMoney(t, 0, 0, 1000)
	reach.ExpectedRevision = 3
	apply(commercialgeo.SetVendorReach, providerID, reach)
	created := request(http.MethodPost, "/v1/service-bookings", f.scope.CustomerID, f.key, purchase, 201)
	apply(commercialgeo.RevokeVendorReach, providerID, commercialgeo.RevokeInput{ExpectedRevision: 4})
	replay = request(http.MethodPost, "/v1/service-bookings", f.scope.CustomerID, f.key, purchase, 201)
	var original, recovered Booking
	if json.Unmarshal(created.Body.Bytes(), &original) != nil || json.Unmarshal(replay.Body.Bytes(), &recovered) != nil ||
		original.ID == "" || original.ID != recovered.ID || original.Revision != recovered.Revision ||
		original.Payment.ID == "" || original.Payment.ID != recovered.Payment.ID || original.Status != recovered.Status ||
		replay.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatal("previous booking authorization did not survive revocation")
	}
	f.assertMoney(t, 1, 0, 1000)
	var savedProof string
	if err := root.QueryRow(ctx, `SELECT authorized_terms->>'ServiceReach' FROM booking.creation_intents WHERE tenant_id=$1`, f.scope.TenantID).Scan(&savedProof); err != nil || len(savedProof) != 64 {
		t.Fatal("missing frozen service reach proof", err)
	}
	exec(`REVOKE SELECT ON configuration.delivery_geographic_locations FROM planext4u_booking_runtime`)
	get(list+"&viewer_address_id="+f.addressID, 503)
	if err := f.service.Ready(ctx); err == nil {
		t.Fatal("readiness missed the geography grant outage")
	}
	exec(`GRANT SELECT ON configuration.delivery_geographic_locations TO planext4u_booking_runtime`)
	get(list+"&viewer_address_id="+f.addressID, 200)
}
