package order

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/qcommerce"
)

const shipmentVendorOne = "30000000-0000-4000-8000-000000000001"
const shipmentVendorTwo = "30000000-0000-4000-8000-000000000002"

func mixedShipmentSnapshot() CheckoutSnapshot {
	s := orderSnapshot()
	s.Lines[0].VendorID = shipmentVendorOne
	other := s.Lines[0]
	other.VendorID = shipmentVendorTwo
	other.VariantID = "variant-grain"
	other.ItemID = "item-grain"
	other.ItemName = "Local grain"
	s.Lines = append(s.Lines, other)
	s.Subtotal.AmountMinor = 40000
	s.Discount.AmountMinor = 3600
	s.ProductTax.AmountMinor = 1600
	s.PlatformFeeTax.AmountMinor = 3
	s.Tax.AmountMinor = 1603
	s.PlatformFee.AmountMinor = 11
	s.DeliveryFee.AmountMinor = 1001
	s.Delivery.Fee = s.DeliveryFee
	s.Fees.AmountMinor = 1012
	s.MarketplaceCommission.AmountMinor = 4800
	s.WalletRedemptionLimit.AmountMinor = 36400
	s.WalletApplied.AmountMinor = 700
	s.WalletPointValueMinor = 100
	s.Total.AmountMinor = 38315
	return s
}

func TestShipmentAllocationConservesEveryMinorUnitAndWholeWalletPoint(t *testing.T) {
	s := mixedShipmentSnapshot()
	if !validSnapshot(s) {
		t.Fatal("invalid synthetic snapshot")
	}
	shipments, err := PlanShipments(s, "40000000-0000-4000-8000-000000000001", StatusPlaced, orderClock())
	if err != nil || len(shipments) != 2 {
		t.Fatalf("plan %+v %v", shipments, err)
	}
	var gross, due, wallet, points, fees, delivery, tax int64
	for _, shipment := range shipments {
		gross += shipment.Total.AmountMinor
		due += shipment.AmountDue.AmountMinor
		wallet += shipment.WalletApplied.AmountMinor
		points += shipment.WalletPoints
		fees += shipment.PlatformFee.AmountMinor
		delivery += shipment.DeliveryFee.AmountMinor
		tax += shipment.PlatformFeeTax.AmountMinor
		if shipment.AmountDue.AmountMinor < 0 || shipment.WalletApplied.AmountMinor != shipment.WalletPoints*100 || len(shipment.Lines) != 1 || shipment.Lines[0].VendorID != shipment.VendorID {
			t.Fatalf("invalid allocation %+v", shipment)
		}
	}
	if gross != 39015 || due != s.Total.AmountMinor || wallet != 700 || points != 7 || fees != 11 || delivery != 1001 || tax != 3 {
		t.Fatalf("allocation lost money: gross=%d due=%d wallet=%d points=%d fees=%d delivery=%d tax=%d", gross, due, wallet, points, fees, delivery, tax)
	}
	s.Lines[0], s.Lines[1] = s.Lines[1], s.Lines[0]
	again, err := PlanShipments(s, "40000000-0000-4000-8000-000000000001", StatusPlaced, orderClock())
	if err != nil || again[0].ID != shipments[0].ID || again[0].AmountDue != shipments[0].AmountDue {
		t.Fatal("cart order changed financial allocation")
	}
	values, err := AllocateShipmentMoney(math.MaxInt64, []int64{math.MaxInt64, math.MaxInt64})
	if err != nil || values[0]+values[1] != math.MaxInt64 {
		t.Fatalf("overflow allocation: %v %v", values, err)
	}
	s.WalletPointValueMinor = 0
	if _, err := PlanShipments(s, "legacy", StatusPlaced, orderClock()); !errors.Is(err, ErrInvalidRequest) {
		t.Fatal("guessed missing wallet denomination")
	}
}

func TestMerchantShipmentsHaveIndependentRevisionsAndNoPrematureDelivery(t *testing.T) {
	now := orderClock()
	service, _ := NewService(func() time.Time { return now })
	scope := orderScope()
	value, _, err := service.Create(scope, "mixed-create-command-001", mixedShipmentSnapshot(), true)
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{value.Shipments[0].ID, value.Shipments[1].ID}
	results := make(chan error, 2)
	var group sync.WaitGroup
	for i, id := range ids {
		group.Add(1)
		go func(i int, id string) {
			defer group.Done()
			_, _, err := service.TransitionShipment(scope, "mixed-accept-command-00"+string(rune('1'+i)), value.ID, id, 1, StatusAccepted, "VENDOR", "")
			results <- err
		}(i, id)
	}
	group.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Fatalf("unrelated merchant revision conflicted: %v", err)
		}
	}
	value, err = service.Get(scope, value.ID)
	if err != nil || value.Status != StatusAccepted {
		t.Fatalf("aggregate after accepts: %+v %v", value, err)
	}
	replay, replayed, err := service.TransitionShipment(scope, "mixed-accept-command-001", value.ID, ids[0], 1, StatusAccepted, "VENDOR", "")
	if err != nil || !replayed || replay.Shipments[0].Revision != 2 {
		t.Fatalf("exact replay: %+v %v", replay, err)
	}
	if _, _, err := service.TransitionShipment(scope, "mixed-accept-command-001", value.ID, ids[1], 1, StatusAccepted, "VENDOR", ""); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("key crossed shipments: %v", err)
	}
	if _, _, err := service.Transition(scope, "mixed-global-vendor-001", value.ID, value.Revision, StatusPacking, "VENDOR", ""); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("aggregate vendor override: %v", err)
	}
	for _, id := range ids {
		s, _ := service.GetShipment(scope, value.ID, id)
		for _, target := range []Status{StatusPacking, StatusReadyForHandover} {
			value, _, err = service.TransitionShipment(scope, "shipment-stage-"+id+"-"+string(target), value.ID, id, s.Revision, target, "VENDOR", "")
			if err != nil {
				t.Fatal(err)
			}
			s, _ = service.GetShipment(scope, value.ID, id)
		}
	}
	for _, target := range []struct {
		status Status
		actor  string
	}{{StatusAssigned, "PLATFORM"}, {StatusPickedUp, "RIDER"}, {StatusOutForDelivery, "RIDER"}} {
		s, _ := service.GetShipment(scope, value.ID, ids[0])
		value, _, err = service.TransitionShipment(scope, "shipment-delivery-"+string(target.status), value.ID, ids[0], s.Revision, target.status, target.actor, "")
		if err != nil {
			t.Fatal(err)
		}
	}
	s, _ := service.GetShipment(scope, value.ID, ids[0])
	value, _, err = service.RecordShipmentPOD(scope, "shipment-proof-command-001", value.ID, ids[0], s.Revision, Proof{PolicyVersion: "private-v1", PhotoAssetID: "photo-synthetic-001"})
	if err != nil || value.Status != StatusReadyForHandover || value.Proof != nil || value.Shipments[0].Proof == nil || value.Shipments[1].Proof != nil {
		t.Fatalf("premature aggregate POD: %+v %v", value, err)
	}
	if _, _, err := service.Transition(scope, "mixed-premature-confirm01", value.ID, value.Revision, StatusCompleted, "CUSTOMER", ""); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("unfinished merchant order completed: %v", err)
	}
	wrong := scope
	wrong.Country = "NG"
	if _, err := service.GetShipment(wrong, value.ID, ids[0]); !errors.Is(err, ErrOrderNotFound) {
		t.Fatalf("cross-country read: %v", err)
	}
}

func TestRejectedShipmentIntentAndCustomerConfirmationStayIndependent(t *testing.T) {
	now := orderClock()
	service, _ := NewService(func() time.Time { return now })
	scope := orderScope()
	value, _, err := service.Create(scope, "reject-mixed-create-0001", mixedShipmentSnapshot(), true)
	if err != nil {
		t.Fatal(err)
	}
	rejected := value.Shipments[1]
	value, _, err = service.TransitionShipment(scope, "reject-mixed-shipment-01", value.ID, rejected.ID, 1, StatusRejected, "VENDOR", "Cannot fulfill stock")
	if err != nil || value.Status != StatusPlaced || value.Shipments[1].RefundState != "PENDING" {
		t.Fatalf("rejection: %+v %v", value, err)
	}
	if _, found, err := service.ClaimRejection(context.Background()); err != nil || found {
		t.Fatal("shipment rejection created a whole-order refund")
	}
	intent, found, err := service.ClaimShipmentRejection(context.Background())
	if err != nil || !found || intent.ShipmentID != rejected.ID || intent.VendorID != rejected.VendorID {
		t.Fatalf("intent %+v %v", intent, err)
	}
	if _, found, err := service.ClaimShipmentRejection(context.Background()); err != nil || found {
		t.Fatal("live lease stolen")
	}
	now = now.Add(61 * time.Second)
	resumed, found, err := service.ClaimShipmentRejection(context.Background())
	if err != nil || !found || resumed.Token == intent.Token {
		t.Fatal("crash did not recover")
	}
	if err := service.FinishShipmentRejection(context.Background(), intent, true); !errors.Is(err, ErrRevisionConflict) {
		t.Fatal("stale receipt completed")
	}
	if err := service.FinishShipmentRejection(context.Background(), resumed, true); err != nil {
		t.Fatal(err)
	}
	value, _ = service.Get(scope, value.ID)
	if value.Shipments[1].RefundState != "REFUNDED" || value.Shipments[0].Status != StatusPlaced {
		t.Fatal("finance completion changed another shipment")
	}
	if err := validateShipmentReturn(value, []ReturnLine{{VariantID: rejected.Lines[0].VariantID, Quantity: 1}}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatal("already-refunded merchant line was returnable")
	}
}

func TestShipmentConfirmationHandlerRequiresCustomerAndStrictCommand(t *testing.T) {
	service, _ := NewService(orderClock)
	handler, _ := NewShipmentHandler(service)
	for _, body := range []string{"null", `{"unexpected":true}`, "{} {}", strings.Repeat(" ", 1025) + "{}"} {
		request := httptest.NewRequest("POST", "/v1/orders/40000000-0000-4000-8000-000000000001/shipments/50000000-0000-4000-8000-000000000001/confirm", strings.NewReader(body))
		request.Header.Set("X-Planext4u-Tenant", "10000000-0000-4000-8000-000000000001")
		request.Header.Set("X-Planext4u-Country", "IN")
		request.Header.Set("X-Planext4u-Subject", "20000000-0000-4000-8000-000000000001")
		request.Header.Set("X-Planext4u-Roles", "CUSTOMER")
		request.Header.Set("If-Match", `"1"`)
		request.Header.Set("Idempotency-Key", "shipment-confirm-command1")
		writer := httptest.NewRecorder()
		handler.ServeHTTP(writer, request)
		if writer.Code != http.StatusUnprocessableEntity {
			t.Fatalf("accepted malformed command %q: %d", body, writer.Code)
		}
	}
	request := httptest.NewRequest("POST", "/v1/orders/40000000-0000-4000-8000-000000000001/shipments/50000000-0000-4000-8000-000000000001/confirm", strings.NewReader("{}"))
	request.Header.Set("X-Planext4u-Roles", "VENDOR")
	writer := httptest.NewRecorder()
	handler.ServeHTTP(writer, request)
	if writer.Code != 403 {
		t.Fatal("vendor confirmed customer receipt")
	}
}

type shipmentConfirmationFixture struct {
	ShipmentOrders
}

func (shipmentConfirmationFixture) TransitionShipment(Scope, string, string, string, int64, Status, string, string) (Order, bool, error) {
	return Order{
		Revision: 7,
		Status:   StatusCompleted,
		Snapshot: CheckoutSnapshot{
			FulfillmentMode: "Q_COMMERCE",
			QCommerceRoute:  &qcommerce.Route{Facility: qcommerce.Facility{Name: "Chennai warehouse"}},
		},
	}, true, nil
}

func TestShipmentConfirmationReturnsOnlyPublicOrderSnapshot(t *testing.T) {
	handler, err := NewShipmentHandler(shipmentConfirmationFixture{})
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest("POST", "/v1/orders/40000000-0000-4000-8000-000000000001/shipments/50000000-0000-4000-8000-000000000001/confirm", strings.NewReader("{}"))
	request.Header.Set("X-Planext4u-Tenant", "10000000-0000-4000-8000-000000000001")
	request.Header.Set("X-Planext4u-Country", "IN")
	request.Header.Set("X-Planext4u-Subject", "20000000-0000-4000-8000-000000000001")
	request.Header.Set("X-Planext4u-Roles", "CUSTOMER")
	request.Header.Set("If-Match", `"1"`)
	request.Header.Set("Idempotency-Key", "shipment-confirm-command1")
	writer := httptest.NewRecorder()
	handler.ServeHTTP(writer, request)
	if writer.Code != http.StatusOK || writer.Header().Get("ETag") != `"7"` || writer.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatalf("shipment replay status or headers changed: %d, %v", writer.Code, writer.Header())
	}
	if body := writer.Body.String(); strings.Contains(body, `"qcommerce_route"`) ||
		!strings.Contains(body, `"fulfillment_summary":{"mode":"Q_COMMERCE","facility_label":"Chennai warehouse"}`) {
		t.Fatal("shipment confirmation did not use the public order snapshot")
	}
}
