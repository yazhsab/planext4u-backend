package order

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

type shipmentReturnTestService interface {
	OrderService
	ShipmentOrders
	ReturnRecoveryQueue
}

func deliverTestShipment(t *testing.T, service shipmentReturnTestService, scope Scope, parentID, shipmentID, key string) Order {
	t.Helper()
	s, err := service.GetShipment(scope, parentID, shipmentID)
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		status Status
		actor  string
	}{{StatusAccepted, "VENDOR"}, {StatusPacking, "VENDOR"}, {StatusReadyForHandover, "VENDOR"}, {StatusAssigned, "PLATFORM"}, {StatusPickedUp, "RIDER"}, {StatusOutForDelivery, "RIDER"}} {
		if shipmentRank(s.Status) >= shipmentRank(step.status) {
			continue
		}
		if _, _, err := service.TransitionShipment(scope, key+"-"+string(step.status), parentID, shipmentID, s.Revision, step.status, step.actor, ""); err != nil {
			t.Fatal(err)
		}
		s, err = service.GetShipment(scope, parentID, shipmentID)
		if err != nil {
			t.Fatal(err)
		}
	}
	value, _, err := service.RecordShipmentPOD(scope, key+"-proof", parentID, shipmentID, s.Revision, Proof{PolicyVersion: "private-v1", PhotoAssetID: "90000000-0000-4000-8000-000000000001"})
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func exerciseIndependentShipmentReturns(t *testing.T, service shipmentReturnTestService, scope Scope, advance func(time.Duration)) {
	t.Helper()
	ctx := context.Background()
	value, _, err := service.Create(scope, "independent-return-create01", mixedShipmentSnapshot(), true)
	if err != nil {
		t.Fatal(err)
	}
	one, two := value.Shipments[0], value.Shipments[1]
	variant := one.Lines[0].VariantID
	value = deliverTestShipment(t, service, scope, value.ID, one.ID, "return-parcel-one")
	if value.Status != StatusPlaced {
		t.Fatalf("other merchant was advanced: %s", value.Status)
	}
	foundAction := false
	for _, action := range value.AllowedActions {
		foundAction = foundAction || action == "REQUEST_RETURN"
	}
	if !foundAction {
		t.Fatal("delivered parcel cannot request a return while another is pending")
	}
	value, _, err = service.RequestReturn(scope, "independent-return-request1", value.ID, value.Revision, []ReturnLine{{VariantID: variant, Quantity: 1}}, "First item is damaged")
	if err != nil || value.Status != StatusPlaced || value.Return.Status != StatusReturnRequested || len(value.Returns) != 1 {
		t.Fatalf("independent request: %+v %v", value, err)
	}
	firstID := value.Return.ID
	if _, _, err := service.RequestReturn(scope, "independent-return-overlap1", value.ID, value.Revision, []ReturnLine{{VariantID: variant, Quantity: 1}}, "Another active case"); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("overlapping return cases: %v", err)
	}
	approvalRevision := value.Revision
	value, _, err = service.DecideReturn(scope, "independent-return-approve1", value.ID, value.Revision, true, "Approved after reviewing evidence")
	if err != nil || value.Status != StatusPlaced || value.Return.Status != StatusReturnApproved {
		t.Fatalf("approval changed fulfillment: %+v %v", value, err)
	}
	intent, found, err := service.ClaimReturnRecovery(ctx)
	if err != nil || !found || intent.ReturnID != firstID {
		t.Fatalf("approval recovery intent: %+v %v", intent, err)
	}
	if err := service.FinishReturnRecovery(ctx, intent, true); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("unfunded case completed recovery: %v", err)
	}
	advance(61 * time.Second)
	resumed, found, err := service.ClaimReturnRecovery(ctx)
	if err != nil || !found || resumed.Token == intent.Token {
		t.Fatalf("return recovery did not survive lease expiry: %+v %v", resumed, err)
	}
	// Fulfillment of a different merchant remains live while this return waits.
	second, _ := service.GetShipment(scope, value.ID, two.ID)
	value, _, err = service.TransitionShipment(scope, "independent-second-accept1", value.ID, two.ID, second.Revision, StatusAccepted, "VENDOR", "")
	if err != nil || value.Status != StatusAccepted || value.Return.Status != StatusReturnApproved {
		t.Fatalf("delivery overwrote active case: %+v %v", value, err)
	}
	value, _, err = service.Transition(scope, "independent-return-received1", value.ID, value.Revision, StatusReturned, "PLATFORM", "Returned item inspected")
	if err != nil || value.Status != StatusAccepted || value.Return.Status != StatusReturned {
		t.Fatalf("return receipt changed fulfillment: %+v %v", value, err)
	}
	value, _, err = service.RecordRefund(scope, "independent-return-refunded1", value.ID, value.Revision, "refund-synthetic-case1", value.Return.RefundAmount)
	if err != nil || value.Status != StatusAccepted || value.Return.Status != StatusRefunded {
		t.Fatalf("refund represented whole order refunded: %+v %v", value, err)
	}
	if err := service.FinishReturnRecovery(ctx, intent, true); !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("stale recovery token acknowledged: %v", err)
	}
	if err := service.FinishReturnRecovery(ctx, resumed, true); err != nil {
		t.Fatal(err)
	}
	if _, _, err := service.RequestReturn(scope, "independent-return-overqty1", value.ID, value.Revision, []ReturnLine{{VariantID: variant, Quantity: 2}}, "Already returned quantity"); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("refunded units returned again: %v", err)
	}
	value, _, err = service.RequestReturn(scope, "independent-return-request2", value.ID, value.Revision, []ReturnLine{{VariantID: variant, Quantity: 1}}, "Second item needs inspection")
	if err != nil || len(value.Returns) != 2 || value.Return.ID == firstID {
		t.Fatalf("second case missing history: %+v %v", value, err)
	}
	secondCaseID := value.Return.ID
	if replay, replayed, err := service.DecideReturn(scope, "independent-return-approve1", value.ID, approvalRevision, true, "Approved after reviewing evidence"); err != nil || !replayed || replay.Return.ID != firstID {
		t.Fatalf("old approval did not replay exactly: %+v %v", replay, err)
	}
	current, _ := service.Get(scope, value.ID)
	if current.Return.ID != secondCaseID || current.Return.Status != StatusReturnRequested {
		t.Fatal("old idempotent reply mutated a newer case")
	}
	value, _, err = service.DecideReturn(scope, "independent-return-reject2", value.ID, value.Revision, false, "No fault confirmed at this review")
	if err != nil || value.Return.Status != StatusReturnRejected {
		t.Fatal(err)
	}
	// Rejected requests do not consume quantities; the customer may submit a
	// later evidence-backed request for the still-unreturned unit.
	value, _, err = service.RequestReturn(scope, "independent-return-request3", value.ID, value.Revision, []ReturnLine{{VariantID: variant, Quantity: 1}}, "New evidence for remaining item")
	if err != nil || len(value.Returns) != 3 {
		t.Fatalf("rejected request consumed a unit: %+v %v", value, err)
	}
	value, _, err = service.DecideReturn(scope, "independent-return-approve3", value.ID, value.Revision, true, "Approved after additional evidence")
	if err != nil {
		t.Fatal(err)
	}
	value, _, err = service.Transition(scope, "independent-return-received3", value.ID, value.Revision, StatusReturned, "PLATFORM", "Second return inspected")
	if err != nil {
		t.Fatal(err)
	}
	value, _, err = service.RecordRefund(scope, "independent-return-refunded3", value.ID, value.Revision, "refund-synthetic-case3", value.Return.RefundAmount)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := service.RequestReturn(scope, "independent-return-doubleqty", value.ID, value.Revision, []ReturnLine{{VariantID: variant, Quantity: 1}}, "No units remain"); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("second refund ignored reserved history: %v", err)
	}
	value = deliverTestShipment(t, service, scope, value.ID, two.ID, "return-parcel-two")
	if value.Status != StatusDeliveredPendingConfirmation || len(value.Returns) != 3 || value.Return.Status != StatusRefunded {
		t.Fatalf("later parcel lost history: %+v", value)
	}
	for _, shipment := range value.Shipments {
		s, _ := service.GetShipment(scope, value.ID, shipment.ID)
		value, _, err = service.TransitionShipment(scope, "return-confirm-"+shipment.ID, value.ID, shipment.ID, s.Revision, StatusCompleted, "CUSTOMER", "")
		if err != nil {
			t.Fatal(err)
		}
	}
	if value.Status != StatusCompleted {
		t.Fatalf("all parcel confirmations did not complete fulfillment: %s", value.Status)
	}
	if previous, found := FindReturnCase(value, firstID); !found || previous.Status != StatusRefunded {
		t.Fatal("old finance recovery lost its immutable case")
	}
}

func TestMixedShipmentReturnsRemainIndependentAndRecoverable(t *testing.T) {
	now := orderClock()
	service, _ := NewService(func() time.Time { return now })
	exerciseIndependentShipmentReturns(t, service, orderScope(), func(delta time.Duration) { now = now.Add(delta) })
}

func TestReturnRoundingConservesDiscountAndNeverAddsInclusiveTax(t *testing.T) {
	snapshot := mixedShipmentSnapshot()
	line := snapshot.Lines[0]
	line.Quantity = 3
	line.UnitPrice.AmountMinor = 100
	line.LineTotal.AmountMinor = 300
	line.DiscountMinor = 1
	line.TaxMinor = 5
	snapshot.Lines = []LineSnapshot{line}
	snapshot.ProductTaxTreatment = "INCLUSIVE"
	prior := map[string]int{}
	sum := int64(0)
	for i := 0; i < 3; i++ {
		amount, err := refundableWithPrior(snapshot, []ReturnLine{{VariantID: line.VariantID, Quantity: 1}}, prior)
		if err != nil {
			t.Fatal(err)
		}
		sum += amount.AmountMinor
		prior[line.VariantID]++
		if amount.AmountMinor < 99 || amount.AmountMinor > 100 {
			t.Fatal(fmt.Sprintf("invalid minor-unit return: %+v", amount))
		}
	}
	if sum != 299 {
		t.Fatalf("discount/tax rounding over-refunded: %d", sum)
	}
}
