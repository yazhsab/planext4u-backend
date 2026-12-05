package checkout

import (
	"context"
	"errors"

	"github.com/yazhsab/planext4u-backend/internal/inventory"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

func (service *Service) ProcessShipmentRejections(ctx context.Context, limit int) (int, error) {
	queue, ok := service.deps.Orders.(order.ShipmentRejectionQueue)
	if ctx == nil || limit < 1 || limit > 100 || !ok {
		return 0, ErrInvalidRequest
	}
	completed := 0
	var failure error
	for range limit {
		intent, found, err := queue.ClaimShipmentRejection(ctx)
		if err != nil {
			return completed, err
		}
		if !found {
			break
		}
		done, err := service.compensateShipmentRejection(ctx, intent)
		if finishErr := queue.FinishShipmentRejection(ctx, intent, done && err == nil); finishErr != nil {
			return completed, finishErr
		}
		if err != nil {
			failure = errors.New("shipment compensation pending; check finance reconciliation")
		}
		if done && err == nil {
			completed++
		}
	}
	return completed, failure
}
func (service *Service) compensateShipmentRejection(ctx context.Context, intent order.ShipmentRejectionIntent) (bool, error) {
	current, err := service.deps.Orders.Get(intent.Scope, intent.OrderID)
	if err != nil {
		return false, err
	}
	var shipment *order.Shipment
	for i := range current.Shipments {
		if current.Shipments[i].ID == intent.ShipmentID {
			shipment = &current.Shipments[i]
			break
		}
	}
	if shipment == nil || shipment.VendorID != intent.VendorID || shipment.Status != order.StatusRejected {
		return false, order.ErrInvalidTransition
	}
	scope := Scope{TenantID: intent.Scope.TenantID, Country: intent.Scope.Country, CustomerID: intent.Scope.CustomerID}
	process, exists, err := service.checkoutProcess(current.Snapshot.PaymentID)
	if err != nil {
		return false, err
	}
	if !exists || process.scope != scope || process.orderID != current.ID || process.reservationID != current.Snapshot.ReservationID {
		return false, payment.ErrReconciliation
	}
	reservationScope := inventory.Scope{TenantID: scope.TenantID, Country: scope.Country}
	reservation, err := service.deps.Inventory.Get(reservationScope, process.reservationID)
	if err != nil {
		return false, err
	}
	if reservation.State != inventory.StateCommitted {
		return false, inventory.ErrInvalidTransition
	}
	lines := make([]inventory.Line, 0, len(shipment.Lines))
	for _, line := range shipment.Lines {
		lines = append(lines, inventory.Line{VariantID: line.VariantID, Quantity: line.Quantity})
	}
	key := "shipment-rejection-" + shipment.ID
	if _, _, err := service.deps.Inventory.Restock(reservationScope, key+"-stock", reservation.ID, lines); err != nil {
		return false, err
	}
	if shipment.CashWalletApplied != nil && shipment.CashWalletApplied.AmountMinor > 0 {
		if _, err := service.refundCash(ctx, scope, key+"-cash", current, shipment.CashWalletApplied.AmountMinor); err != nil {
			return false, err
		}
	}
	if shipment.WalletPoints > 0 {
		if process.walletDebitID == "" {
			return false, payment.ErrReconciliation
		}
		_, _, err := service.deps.Wallet.RefundDebit(wallet.Scope{TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID}, key+"-wallet", process.walletDebitID, shipment.ID, shipment.WalletPoints)
		if err != nil {
			return false, err
		}
	}
	paymentScope := payment.Scope{TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID}
	value, err := service.deps.Payment.Get(paymentScope, current.Snapshot.PaymentID)
	if err != nil {
		return false, err
	}
	if value.ID != current.Snapshot.PaymentID || value.OrderReference != reservation.OrderReference || value.Amount.AmountMinor != current.Snapshot.Total.AmountMinor || value.Amount.Currency != shipment.AmountDue.Currency {
		return false, payment.ErrReconciliation
	}
	if value.Method == payment.MethodCOD {
		authority, ok := service.deps.Payment.(interface {
			RegisterCODAllocations(context.Context, payment.Scope, string, []payment.CODAllocationSpec) error
			SettleCODAllocation(context.Context, payment.Scope, string, string, payment.Money, bool) (payment.CODAllocation, error)
		})
		if !ok {
			return false, payment.ErrProviderUnavailable
		}
		specs := []payment.CODAllocationSpec{}
		for _, part := range current.Shipments {
			specs = append(specs, payment.CODAllocationSpec{ID: part.ID, Amount: payment.Money{AmountMinor: part.AmountDue.AmountMinor, Currency: part.AmountDue.Currency}})
		}
		if err := authority.RegisterCODAllocations(ctx, paymentScope, value.ID, specs); err != nil {
			return false, err
		}
		allocation, err := authority.SettleCODAllocation(ctx, paymentScope, value.ID, shipment.ID, payment.Money{AmountMinor: shipment.AmountDue.AmountMinor, Currency: shipment.AmountDue.Currency}, false)
		return err == nil && allocation.Status == "CANCELLED", err
	}
	if shipment.AmountDue.AmountMinor == 0 {
		return true, nil
	}
	refunder, ok := service.deps.Payment.(payment.AllocationRefunder)
	if !ok {
		return false, payment.ErrProviderUnavailable
	}
	result, err := refunder.RefundAllocationOnce(ctx, paymentScope, value.ID, shipment.ID, payment.Money{AmountMinor: shipment.AmountDue.AmountMinor, Currency: shipment.AmountDue.Currency}, "Merchant rejected the shipment")
	return err == nil && result.Status == payment.StatusRefunded, err
}
