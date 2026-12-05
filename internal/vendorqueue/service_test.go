package vendorqueue

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/yazhsab/planext4u-backend/internal/booking"
	"github.com/yazhsab/planext4u-backend/internal/food"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const vendor = "30000000-0000-4000-8000-000000000001"
const tenant = "10000000-0000-4000-8000-000000000001"
const customer = "20000000-0000-4000-8000-000000000001"
const itemID = "40000000-0000-4000-8000-000000000001"

type repoStub struct {
	approved bool
	refs     []Reference
	scope    Scope
}

func (repo *repoStub) Approved(_ context.Context, scope Scope) (bool, error) {
	return repo.approved && scope.TenantID == repo.scope.TenantID && scope.Country == repo.scope.Country && scope.VendorID == repo.scope.VendorID, nil
}
func (repo *repoStub) List(_ context.Context, _ Scope, _ *Cursor, _ int) ([]Reference, error) {
	return repo.refs, nil
}
func (repo *repoStub) Find(_ context.Context, scope Scope, kind, id string) (Reference, error) {
	if scope.VendorID != repo.scope.VendorID {
		return Reference{}, ErrNotFound
	}
	for _, ref := range repo.refs {
		if ref.ID == id && ref.Kind == kind {
			return ref, nil
		}
	}
	return Reference{}, ErrNotFound
}

type productStub struct {
	value   order.Order
	replays map[string]order.Order
}

func (stub *productStub) Get(scope order.Scope, id string) (order.Order, error) {
	if scope.CustomerID != customer || id != stub.value.ID {
		return order.Order{}, order.ErrOrderNotFound
	}
	return stub.value, nil
}
func (stub *productStub) Transition(_ order.Scope, key, _ string, revision int64, status order.Status, _ string, _ string) (order.Order, bool, error) {
	if old, ok := stub.replays[key]; ok {
		return old, true, nil
	}
	if revision != stub.value.Revision {
		return order.Order{}, false, order.ErrRevisionConflict
	}
	stub.value.Revision++
	stub.value.Status = status
	stub.replays[key] = stub.value
	return stub.value, false, nil
}

type mealsStub struct {
	FoodOrders
	called bool
}

func (stub *mealsStub) RestaurantTransition(actor food.Actor, _ string, _ string, _ int64, input food.RestaurantTransitionRequest) (food.Order, bool, error) {
	if actor.Subject != vendor || !contains(actor.Roles, "RESTAURANT_VENDOR") {
		return food.Order{}, false, food.ErrForbidden
	}
	stub.called = true
	return food.Order{ID: itemID, Revision: 2, Status: input.Status, Total: food.Money{Currency: "INR"}}, false, nil
}

type bookingStub struct {
	Bookings
	value booking.Booking
	otp   string
	photo string
}

func (stub *bookingStub) Get(_ booking.Actor, _ string) (booking.Booking, error) {
	return stub.value, nil
}
func (stub *bookingStub) Start(actor booking.Actor, _ string, _ string, _ int64, otp string) (booking.Booking, bool, error) {
	if actor.Subject != vendor || !contains(actor.Roles, "VENDOR") {
		return booking.Booking{}, false, booking.ErrForbidden
	}
	stub.otp = otp
	stub.value.Status = booking.StatusInProgress
	stub.value.Revision++
	return stub.value, false, nil
}
func (stub *bookingStub) Complete(_ booking.Actor, _ string, _ string, _ int64, photo string) (booking.Booking, bool, error) {
	stub.photo = photo
	stub.value.Status = booking.StatusCompletedPendingConfirmation
	stub.value.Revision++
	return stub.value, false, nil
}
func fixture(t *testing.T) (*Service, *repoStub, *productStub, *bookingStub) {
	t.Helper()
	scope := Scope{TenantID: tenant, Country: "IN", VendorID: vendor}
	now := time.Now().UTC()
	repo := &repoStub{approved: true, scope: scope, refs: []Reference{{ID: itemID, Kind: "PRODUCT", CustomerID: customer, UpdatedAt: now}}}
	products := &productStub{value: order.Order{ID: itemID, Revision: 1, Status: order.StatusPlaced, Snapshot: order.CheckoutSnapshot{Lines: []order.LineSnapshot{{VendorID: vendor, LineTotal: order.Money{AmountMinor: 1000}}}, Total: order.Money{Currency: "INR", AmountMinor: 1000}}, UpdatedAt: now}, replays: map[string]order.Order{}}
	bookings := &bookingStub{value: booking.Booking{ID: itemID, Revision: 1, Status: booking.StatusStartOTPRequired, StartOTP: "654321", Offering: booking.Offering{ProviderID: vendor, Name: "Verified service"}, Price: booking.Money{Currency: "INR"}, UpdatedAt: now}}
	service, err := New(repo, products, &mealsStub{}, bookings, func(_ context.Context, scope order.Scope, key, id string, rev int64, reason string) (order.Order, bool, error) {
		return products.Transition(scope, key, id, rev, order.StatusRejected, "VENDOR", reason)
	})
	if err != nil {
		t.Fatal(err)
	}
	return service, repo, products, bookings
}
func TestQueueMutatesCanonicalSourceAndReplaysAfterTimeout(t *testing.T) {
	service, repo, products, _ := fixture(t)
	scope := repo.scope
	value, replay, err := service.Transition(t.Context(), scope, "queue-timeout-key-0001", "PRODUCT", itemID, 1, Command{Status: "ACCEPTED"})
	if err != nil || replay || value.Revision != 2 || products.value.Status != order.StatusAccepted {
		t.Fatalf("canonical transition: %+v %v", value, err)
	}
	value, replay, err = service.Transition(t.Context(), scope, "queue-timeout-key-0001", "PRODUCT", itemID, 1, Command{Status: "ACCEPTED"})
	if err != nil || !replay || value.Revision != 2 {
		t.Fatalf("replay: %+v %v", value, err)
	}
	if _, _, err = service.Transition(t.Context(), scope, "queue-stale-key-000001", "PRODUCT", itemID, 1, Command{Status: "PACKING"}); !errors.Is(err, order.ErrRevisionConflict) {
		t.Fatalf("stale command: %v", err)
	}
	if _, _, err = service.Transition(t.Context(), scope, "queue-delivered-key-01", "PRODUCT", itemID, 2, Command{Status: "COMPLETED"}); !errors.Is(err, ErrInvalid) {
		t.Fatal("vendor finalized customer order")
	}
}
func TestQueueRedactsOtherMerchantAndBookingSecrets(t *testing.T) {
	service, repo, products, _ := fixture(t)
	products.value.Snapshot.Lines[0].ItemName = "Owned product"
	products.value.Snapshot.Lines[0].VariantName = "Blue / large"
	products.value.Snapshot.Lines[0].Quantity = 2
	products.value.Snapshot.Lines = append(products.value.Snapshot.Lines, order.LineSnapshot{VendorID: "other-vendor", ItemName: "Other merchant private product", LineTotal: order.Money{AmountMinor: 9000}})
	products.value.Snapshot.Total.AmountMinor = 10000
	page, err := service.List(t.Context(), repo.scope, "", 100)
	if err != nil || page.Items[0].Total.AmountMinor != 1000 || len(page.Items[0].AllowedActions) != 0 {
		t.Fatalf("multi merchant projection: %+v %v", page, err)
	}
	if lines := page.Items[0].Lines; len(lines) != 1 || lines[0].Name != "Owned product" || lines[0].Variant != "Blue / large" || lines[0].Quantity != 2 || lines[0].Options == nil {
		t.Fatalf("own preparation details: %+v", lines)
	}
	encoded, _ := json.Marshal(page)
	if strings.Contains(string(encoded), "Other merchant private product") {
		t.Fatal("another merchant's preparation snapshot entered the queue")
	}
	repo.refs[0].Kind = "SERVICE"
	page, err = service.List(t.Context(), repo.scope, "", 100)
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ = json.Marshal(page)
	for _, private := range []string{"654321", customer, "Other merchant private product"} {
		if strings.Contains(string(encoded), private) {
			t.Fatalf("private value in queue: %s", private)
		}
	}
	if page.Items[0].Lines == nil || len(page.Items[0].Lines) != 0 {
		t.Fatal("service queue must contain an empty preparation list")
	}
}

func TestBookingQueueDestinationRequiresAcceptedActiveService(t *testing.T) {
	address := &booking.ServiceAddress{AddressID: itemID, Revision: 2, Label: "Home", Line1: "Private service destination", PostalCode: "600001", Locality: "Chennai", Country: "IN"}
	for _, status := range []booking.Status{booking.StatusRequested, booking.StatusDeclined, booking.StatusCancelled, booking.StatusCompleted} {
		item := bookingItem(booking.Booking{Status: status, ServiceAddress: address})
		if item.ServiceAddress != nil {
			t.Fatalf("destination disclosed for %s", status)
		}
	}
	item := bookingItem(booking.Booking{Status: booking.StatusAccepted, ServiceAddress: address})
	if item.ServiceAddress == nil || item.ServiceAddress.Line1 != address.Line1 || len(item.AllowedActions) != 1 {
		t.Fatalf("accepted destination: %+v", item)
	}
	item.ServiceAddress.Line1 = "Mutated response"
	if address.Line1 != "Private service destination" {
		t.Fatal("queue mutated canonical address")
	}
	missing := bookingItem(booking.Booking{Status: booking.StatusAccepted})
	if len(missing.AllowedActions) != 0 {
		t.Fatal("legacy booking without a destination advertised travel")
	}
}

func TestQueueRequiredActionErrorsAreNotRetryableServerFailures(t *testing.T) {
	for _, item := range []struct {
		err  error
		code string
	}{
		{booking.ErrAddressRequired, "SERVICE_ADDRESS_REQUIRED"},
		{media.ErrExpired, "SERVICE_EVIDENCE_INVALID"},
	} {
		writer := httptest.NewRecorder()
		problem(writer, httptest.NewRequest("POST", "/v1/vendor/queue/SERVICE/"+itemID+"/transition", nil), item.err)
		if writer.Code != http.StatusUnprocessableEntity || !strings.Contains(writer.Body.String(), item.code) || !strings.Contains(writer.Body.String(), `"retryable":false`) {
			t.Fatalf("required action error: %d %s", writer.Code, writer.Body.String())
		}
	}
}

func TestFoodQueuePreservesPreparationSnapshotWithoutPrivateIdentifiers(t *testing.T) {
	value := food.Order{ID: itemID, CustomerID: customer, RestaurantID: vendor, Revision: 2, Status: food.StatusAccepted, Payment: food.Payment{Reference: "private-payment-reference"}, Lines: []food.CartLine{{MenuItemID: "private-menu-id", Name: "Vegetable biryani", Quantity: 2, Note: "No peanuts", Options: []food.PricedOption{{ID: "private-option-id", Name: "Extra rice"}, {ID: "private-option-id-2", Name: "Mild"}}}}}
	item := foodItem(value)
	if len(item.Lines) != 1 || item.Lines[0].Name != "Vegetable biryani" || item.Lines[0].Quantity != 2 || item.Lines[0].Note != "No peanuts" || strings.Join(item.Lines[0].Options, ", ") != "Extra rice, Mild" {
		t.Fatalf("preparation snapshot missing: %+v", item.Lines)
	}
	encoded, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{customer, vendor, "private-payment-reference", "private-menu-id", "private-option-id"} {
		if strings.Contains(string(encoded), private) {
			t.Fatalf("private source identifier in queue: %s", private)
		}
	}
}

func TestFoodQueueNeverAllowsUncapturedPreparation(t *testing.T) {
	for _, status := range []food.OrderStatus{food.StatusPendingPayment, food.StatusPendingRestaurant} {
		item := foodItem(food.Order{ID: itemID, Revision: 1, Status: status, Payment: food.Payment{Status: "AUTHORISATION_PENDING"}})
		if len(item.AllowedActions) != 0 {
			t.Fatalf("unpaid status %s exposed preparation actions: %+v", status, item.AllowedActions)
		}
	}
	item := foodItem(food.Order{ID: itemID, Revision: 2, Status: food.StatusPendingRestaurant, Payment: food.Payment{Status: "CAPTURED"}})
	if len(item.AllowedActions) != 2 {
		t.Fatal("captured restaurant order lost its queue actions")
	}
}
func TestQueueRequiresApprovalScopeBoundCursorAndCorrectRole(t *testing.T) {
	service, repo, _, _ := fixture(t)
	repo.refs = append(repo.refs, Reference{ID: "40000000-0000-4000-8000-000000000002", Kind: "PRODUCT", UpdatedAt: time.Now()})
	page, err := service.List(t.Context(), repo.scope, "", 1)
	if err != nil || page.NextCursor == "" {
		t.Fatalf("cursor: %+v %v", page, err)
	}
	history := repo.scope
	history.View = "history"
	if _, err = service.List(t.Context(), history, page.NextCursor, 1); !errors.Is(err, ErrInvalid) {
		t.Fatalf("cursor view escaped: %v", err)
	}
	repo.approved = false
	if _, _, err = service.Transition(t.Context(), repo.scope, "queue-approval-key-001", "PRODUCT", itemID, 1, Command{Status: "ACCEPTED"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("unapproved vendor: %v", err)
	}
	handler, _ := NewHandler(service)
	request := httptest.NewRequest("GET", "/v1/vendor/queue", nil)
	request.Header.Set("X-Planext4u-Roles", "CUSTOMER")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != 403 {
		t.Fatalf("wrong role %d", response.Code)
	}
}
func TestServiceStartAndCompletionUseRequiredEvidence(t *testing.T) {
	service, repo, _, bookings := fixture(t)
	repo.refs[0].Kind = "SERVICE"
	if _, _, err := service.Transition(t.Context(), repo.scope, "queue-start-key-000001", "SERVICE", itemID, 1, Command{Status: "START", OTP: "123456"}); err != nil || bookings.otp != "123456" {
		t.Fatalf("start: %v", err)
	}
	if _, _, err := service.Transition(t.Context(), repo.scope, "queue-photo-key-000001", "SERVICE", itemID, 2, Command{Status: "COMPLETE_WITH_EVIDENCE", PhotoAssetID: "50000000-0000-4000-8000-000000000001"}); err != nil || bookings.photo == "" {
		t.Fatalf("complete: %v", err)
	}
	if _, _, err := service.Transition(t.Context(), repo.scope, "queue-photo-key-000002", "SERVICE", itemID, 3, Command{Status: "COMPLETED"}); !errors.Is(err, ErrInvalid) {
		t.Fatal("vendor bypassed customer confirmation")
	}
}
func TestQueueHTTPRejectsInjectedIdentityMissingRevisionAndRetiredWork(t *testing.T) {
	service, repo, _, _ := fixture(t)
	handler, _ := NewHandler(service)
	for _, test := range []struct{ body, revision string }{{`{"status":"ACCEPTED","customer_id":"injected"}`, `"1"`}, {`{"status":"ACCEPTED"}`, "1"}, {`{"status":"START","otp":"123456","photo_asset_id":"injected"}`, `"1"`}, {`{"status":"ACCEPTED"}` + strings.Repeat(" ", 4096), `"1"`}, {`{"status":"REJECTED","reason":"` + strings.Repeat("é", 251) + `"}`, `"1"`}} {
		request := httptest.NewRequest("POST", "/v1/vendor/queue/PRODUCT/"+itemID+"/transition", strings.NewReader(test.body))
		request.Header.Set("X-Planext4u-Roles", "VENDOR")
		request.Header.Set("X-Planext4u-Tenant", repo.scope.TenantID)
		request.Header.Set("X-Planext4u-Country", "IN")
		request.Header.Set("X-Planext4u-Subject", vendor)
		request.Header.Set("Idempotency-Key", "queue-handler-key-0001")
		request.Header.Set("If-Match", test.revision)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != 422 {
			t.Fatalf("unsafe payload %d %s", response.Code, response.Body.String())
		}
	}
	response := httptest.NewRecorder()
	LegacyHandler(response, httptest.NewRequest(http.MethodPost, "/v1/vendor/work/legacy/transition", nil))
	if response.Code != 410 {
		t.Fatal("legacy mutable work retained")
	}
}
