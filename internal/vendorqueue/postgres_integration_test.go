//go:build integration

package vendorqueue

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/participants"
	"os"
	"strings"
	"testing"
	"time"
)

func TestPostgresQueueCanonicalOrderOwnershipPaginationReplayAndDashboard(t *testing.T) {
	databaseURL := os.Getenv("VENDOR_QUEUE_DATABASE_TEST_URL")
	if databaseURL == "" {
		t.Skip("VENDOR_QUEUE_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	catalogue, err := migrations.Discover("../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	runner, _ := migrations.NewRunner(conn.Conn())
	if err = runner.Up(ctx, catalogue, "all"); err != nil {
		t.Fatal(err)
	}
	conn.Release()
	now := time.Now().UTC().Truncate(time.Microsecond)
	scope := Scope{TenantID: uuid.NewString(), Country: "IN", VendorID: uuid.NewString()}
	sourceCustomer := uuid.NewString()
	approve := func(value Scope) {
		t.Helper()
		if _, err := pool.Exec(ctx, `INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'local',$1,$3) ON CONFLICT DO NOTHING`, value.VendorID, value.TenantID, now); err != nil {
			t.Fatal(err)
		}
		_, err := pool.Exec(ctx, `INSERT INTO supply.vendor_applications (id,tenant_id,country,vendor_identity_id,revision,status,business_name,business_type,contact_name,verified,created_at,updated_at) VALUES ($1,$2,$3,$4,1,'APPROVED','Queue fixture','SOLE_PROPRIETOR','Fixture Owner',true,$5,$5)`, uuid.NewString(), value.TenantID, value.Country, value.VendorID, now)
		if err != nil {
			t.Fatal(err)
		}
	}
	approve(scope)
	other := scope
	other.VendorID = uuid.NewString()
	approve(other)
	country := scope
	country.Country = "NG"
	approve(country)
	tenantScope := scope
	tenantScope.TenantID = uuid.NewString()
	tenantScope.VendorID = uuid.NewString()
	approve(tenantScope)
	source, _ := order.NewPostgresService(pool, func() time.Time { return now })
	repo, _ := NewPostgresRepository(pool)
	service, err := New(repo, source, &mealsStub{}, &bookingStub{}, func(_ context.Context, scope order.Scope, key, id string, revision int64, reason string) (order.Order, bool, error) {
		return source.Transition(scope, key, id, revision, order.StatusRejected, "VENDOR", reason)
	})
	if err != nil {
		t.Fatal(err)
	}
	create := func(vendorID string) order.Order {
		t.Helper()
		snapshot := queueSnapshot(now, vendorID)
		value, _, err := source.Create(order.Scope{TenantID: scope.TenantID, Country: scope.Country, CustomerID: sourceCustomer}, "vendor-queue-order-"+uuid.NewString(), snapshot, true)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	first := create(scope.VendorID)
	_ = create(scope.VendorID)
	privateOther := create(other.VendorID)
	page, err := service.List(ctx, scope, "", 1)
	if err != nil || len(page.Items) != 1 || page.NextCursor == "" {
		t.Fatalf("first page %+v %v", page, err)
	}
	next, err := service.List(ctx, scope, page.NextCursor, 1)
	if err != nil || len(next.Items) != 1 || next.Items[0].ID == page.Items[0].ID || next.NextCursor != "" {
		t.Fatalf("second page %+v %v", next, err)
	}
	for _, isolated := range []Scope{country, tenantScope} {
		result, err := service.List(ctx, isolated, "", 100)
		if err != nil || len(result.Items) != 0 {
			t.Fatalf("queue crossed tenant/country: %+v %v", result, err)
		}
	}
	if _, _, err = service.Transition(ctx, scope, "vendor-owner-denial-key01", "PRODUCT", privateOther.ID, 1, Command{Status: "ACCEPTED"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("wrong vendor mutation: %v", err)
	}
	accepted, replay, err := service.Transition(ctx, scope, "vendor-accept-key-000001", "PRODUCT", first.ID, 1, Command{Status: "ACCEPTED"})
	if err != nil || replay || accepted.Status != "ACCEPTED" {
		t.Fatalf("accept: %+v %v", accepted, err)
	}
	accepted, replay, err = service.Transition(ctx, scope, "vendor-accept-key-000001", "PRODUCT", first.ID, 1, Command{Status: "ACCEPTED"})
	if err != nil || !replay || accepted.Revision != 2 {
		t.Fatalf("replay: %+v %v", accepted, err)
	}
	if _, _, err = service.Transition(ctx, scope, "vendor-packing-stale-001", "PRODUCT", first.ID, 1, Command{Status: "PACKING"}); !errors.Is(err, order.ErrRevisionConflict) {
		t.Fatalf("stale revision: %v", err)
	}
	for _, status := range []string{"PACKING", "READY_FOR_HANDOVER"} {
		accepted, _, err = service.Transition(ctx, scope, "vendor-step-"+uuid.NewString(), "PRODUCT", first.ID, accepted.Revision, Command{Status: status})
		if err != nil {
			t.Fatal(err)
		}
	}
	actual, err := source.Get(order.Scope{TenantID: scope.TenantID, Country: scope.Country, CustomerID: sourceCustomer}, first.ID)
	if err != nil || actual.Status != order.StatusReadyForHandover {
		t.Fatalf("source did not change: %+v %v", actual, err)
	}
	count, sales, err := repo.Dashboard(ctx, scope)
	if err != nil || count != 2 || sales.AmountMinor != 0 || sales.Currency != "INR" {
		t.Fatalf("canonical dashboard: count=%d sales=%+v err=%v", count, sales, err)
	}
	bytes, _ := json.Marshal(page)
	if stringsContain(string(bytes), sourceCustomer, scope.VendorID, "private fixture address") {
		t.Fatal("queue disclosed source private fields")
	}
	if _, err = service.List(ctx, other, page.NextCursor, 1); !errors.Is(err, ErrInvalid) {
		t.Fatalf("cursor crossed vendor: %v", err)
	}

	mixedSnapshot := queueSnapshot(now, scope.VendorID)
	otherLine := mixedSnapshot.Lines[0]
	otherLine.VendorID = other.VendorID
	otherLine.VariantID = uuid.NewString()
	otherLine.ItemID = uuid.NewString()
	otherLine.ItemName = "Other merchant private item"
	mixedSnapshot.Lines = append(mixedSnapshot.Lines, otherLine)
	mixedSnapshot.Subtotal.AmountMinor = 2000
	mixedSnapshot.Total.AmountMinor = 2000
	mixed, _, err := source.Create(order.Scope{TenantID: scope.TenantID, Country: scope.Country, CustomerID: sourceCustomer}, "mixed-vendor-queue-create01", mixedSnapshot, true)
	if err != nil || len(mixed.Shipments) != 2 {
		t.Fatalf("mixed creation: %+v %v", mixed, err)
	}
	oneShipment, _ := order.FindVendorShipment(mixed, scope.VendorID)
	twoShipment, _ := order.FindVendorShipment(mixed, other.VendorID)
	if _, _, err := service.Transition(ctx, scope, "mixed-foreign-shipment001", "PRODUCT", mixed.ID, 1, Command{ShipmentID: twoShipment.ID, Status: "ACCEPTED"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("merchant selected another shipment: %v", err)
	}
	acceptedShipment, _, err := service.Transition(ctx, scope, "mixed-owned-accept-key001", "PRODUCT", mixed.ID, 1, Command{ShipmentID: oneShipment.ID, Status: "ACCEPTED"})
	if err != nil || acceptedShipment.Revision != 2 || acceptedShipment.ShipmentID != oneShipment.ID || acceptedShipment.Total.AmountMinor != 1000 || len(acceptedShipment.Lines) != 1 {
		t.Fatalf("owned shipment command: %+v %v", acceptedShipment, err)
	}
	otherPage, err := service.List(ctx, Scope{TenantID: scope.TenantID, Country: scope.Country, VendorID: other.VendorID, View: "active"}, "", 100)
	if err != nil {
		t.Fatal(err)
	}
	foundMixed := false
	for _, item := range otherPage.Items {
		if item.ID == mixed.ID {
			foundMixed = true
			if item.Status != "PLACED" || item.Revision != 1 || item.ShipmentID != twoShipment.ID {
				t.Fatalf("another merchant advanced own shipment: %+v", item)
			}
		}
	}
	if !foundMixed {
		t.Fatal("mixed shipment missing from own queue")
	}
	rejectedShipment, _, err := service.Transition(ctx, other, "mixed-owned-reject-key001", "PRODUCT", mixed.ID, 1, Command{ShipmentID: twoShipment.ID, Status: "REJECTED", Reason: "Stock is unavailable"})
	if err != nil || rejectedShipment.RefundState != "PENDING" || rejectedShipment.Status != "REJECTED" {
		t.Fatalf("rejection pending finance: %+v %v", rejectedShipment, err)
	}
	active, err := service.List(ctx, Scope{TenantID: scope.TenantID, Country: scope.Country, VendorID: other.VendorID, View: "active"}, "", 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range active.Items {
		if item.ID == mixed.ID {
			t.Fatal("own rejected parcel remained active because parent is accepted")
		}
	}
	history, err := service.List(ctx, Scope{TenantID: scope.TenantID, Country: scope.Country, VendorID: other.VendorID, View: "history"}, "", 100)
	if err != nil || len(history.Items) != 1 || history.Items[0].ShipmentID != twoShipment.ID {
		t.Fatalf("own shipment history: %+v %v", history, err)
	}
	encoded, _ := json.Marshal(acceptedShipment)
	if stringsContain(string(encoded), sourceCustomer, other.VendorID, "Other merchant private item") {
		t.Fatal("shipment response disclosed another merchant or customer identity")
	}
	// An approved vendor application cannot override the participant lifecycle.
	lifecycle, _ := participants.NewService(pool, func() time.Time { return now })
	applyParticipant := func(action string, payload any) {
		t.Helper()
		raw, _ := json.Marshal(payload)
		a := participants.Authorization{TenantID: scope.TenantID, Country: scope.Country, ChangeID: uuid.NewString(), RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Verified participant operational acceptance"}
		if err := lifecycle.Apply(ctx, a, action, scope.VendorID, raw); err != nil {
			t.Fatal(err)
		}
	}
	applyParticipant(participants.Register, participants.Input{IdentityID: scope.VendorID, Roles: []string{participants.Roles[0]}, PrimaryRole: participants.Roles[0]})
	if _, err = service.List(ctx, scope, "", 100); !errors.Is(err, ErrForbidden) {
		t.Fatal("REGISTERED vendor received queue", err)
	}
	if _, _, err = service.Transition(ctx, scope, "registered-cannot-pack-001", "PRODUCT", mixed.ID, 2, Command{ShipmentID: oneShipment.ID, Status: "PACKING"}); !errors.Is(err, ErrForbidden) {
		t.Fatal("REGISTERED vendor accepted work", err)
	}
	applyParticipant(participants.SetStatus, participants.StatusInput{IdentityID: scope.VendorID, ExpectedRevision: 1, Status: participants.Online, VerificationReference: "independent-onboarding-review"})
	if _, err = service.List(ctx, scope, "", 100); err != nil {
		t.Fatal("verified ONLINE vendor queue blocked", err)
	}
	applyParticipant(participants.SetStatus, participants.StatusInput{IdentityID: scope.VendorID, ExpectedRevision: 2, Status: participants.Rejected})
	if _, err = service.List(ctx, scope, "", 100); !errors.Is(err, ErrForbidden) {
		t.Fatal("REJECTED vendor received queue", err)
	}
}
func stringsContain(value string, values ...string) bool {
	for _, candidate := range values {
		if strings.Contains(value, candidate) {
			return true
		}
	}
	return false
}
func queueSnapshot(now time.Time, vendorID string) order.CheckoutSnapshot {
	zero := order.Money{Currency: "INR"}
	amount := order.Money{Currency: "INR", AmountMinor: 1000}
	return order.CheckoutSnapshot{CartRevision: 1, Lines: []order.LineSnapshot{{VariantID: uuid.NewString(), ItemID: uuid.NewString(), ItemName: "Product", VariantName: "Standard", Quantity: 1, UnitPrice: amount, LineTotal: amount, VendorID: vendorID, VendorTier: "STANDARD", CommercialRuleSource: "PLAN_DEFAULT"}}, Address: order.AddressSnapshot{AddressID: uuid.NewString(), Label: "private fixture address", PostalCode: "600001", Locality: "Chennai"}, Delivery: order.DeliverySnapshot{SlotID: uuid.NewString(), WindowStart: now, WindowEnd: now.Add(time.Hour), Fee: zero}, Subtotal: amount, Discount: zero, Tax: zero, Fees: zero, ProductTax: zero, ProductTaxTreatment: "INCLUSIVE", PlatformFee: zero, PlatformFeeTax: zero, DeliveryFee: zero, MarketplaceCommission: zero, WalletRedemptionLimit: zero, WalletApplied: zero, Total: amount, PricingPolicyVersion: "pricing-v1", CommercialPolicyVersion: "commercial-v1", ReservationID: uuid.NewString(), PaymentID: uuid.NewString(), PaymentMethod: "COD"}
}
