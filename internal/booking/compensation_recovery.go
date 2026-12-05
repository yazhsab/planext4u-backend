package booking

import "context"

func (service *Service) finishDeclineLocked(value *Booking) {
	if compensateDeclinedBooking(context.Background(), service.payments, service.wallet, value) != nil {
		return
	}
	service.transitionLocked(value, StatusDeclined, "SYSTEM", "Provider decline compensation intent recorded")
	service.bookings[value.ID] = cloneBooking(*value)
}

func (service *Service) RecoverProviderDeclines(ctx context.Context, limit int) (int, error) {
	if ctx == nil || limit < 1 || limit > 100 {
		return 0, ErrInvalidRequest
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	count, inspected := 0, 0
	for _, value := range service.bookings {
		if err := ctx.Err(); err != nil {
			return count, err
		}
		if value.Status != StatusDeclineRequested {
			continue
		}
		if inspected >= limit {
			break
		}
		inspected++
		service.finishDeclineLocked(&value)
		if value.Status == StatusDeclined {
			count++
		}
	}
	return count, nil
}
