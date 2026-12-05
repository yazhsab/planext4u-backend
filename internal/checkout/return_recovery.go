package checkout

import (
	"context"
	"errors"

	"github.com/yazhsab/planext4u-backend/internal/order"
)

func (service *Service) RecoverReturns(ctx context.Context, limit int) (int, error) {
	queue, ok := service.deps.Orders.(order.ReturnRecoveryQueue)
	if ctx == nil || limit < 1 || limit > 100 || !ok {
		return 0, ErrInvalidRequest
	}
	count := 0
	var failure error
	for range limit {
		intent, found, err := queue.ClaimReturnRecovery(ctx)
		if err != nil {
			return count, err
		}
		if !found {
			break
		}
		value, err := service.deps.Orders.Get(intent.Scope, intent.OrderID)
		done := false
		if err == nil {
			item, found := order.FindReturnCase(value, intent.ReturnID)
			if !found {
				err = order.ErrReturnNotFound
			} else if item.Status == order.StatusRefunded {
				done = true
			} else if value.Return == nil || value.Return.ID != intent.ReturnID {
				err = order.ErrInvalidTransition
			} else {
				scope := Scope{TenantID: intent.Scope.TenantID, Country: intent.Scope.Country, CustomerID: intent.Scope.CustomerID}
				if returnState(value, order.StatusReturnApproved) {
					result, receiveErr := service.receiveApprovedReturn(ctx, scope, "return-recovery-"+intent.ReturnID, value)
					err = receiveErr
					done = receiveErr == nil && returnState(result.Order, order.StatusRefunded)
				} else if returnState(value, order.StatusReturned) {
					result, _, finalizeErr := service.FinalizeProviderRefund("return-final-"+intent.ReturnID, value.Snapshot.PaymentID)
					err = finalizeErr
					done = finalizeErr == nil && returnState(result, order.StatusRefunded)
				} else {
					err = order.ErrInvalidTransition
				}
			}
		}
		if err := queue.FinishReturnRecovery(ctx, intent, done && err == nil); err != nil {
			return count, err
		}
		if done && err == nil {
			count++
		}
		if err != nil {
			failure = errors.New("return recovery pending")
		}
	}
	return count, failure
}
