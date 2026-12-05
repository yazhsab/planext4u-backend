package booking

import "context"

// Newly authorized bookings retain their original commercial cancellation and
// reschedule policy. Legacy rows have no recoverable full policy snapshot and
// deliberately retain the pre-intent current-policy behavior.
func bookingCommercialPolicy(ctx context.Context, query bookingQuerier, value Booking) (Policy, error) {
	intent, found, err := scanCreateIntent(query.QueryRow(ctx, createIntentSelect+` WHERE id=$1`, value.ID))
	if err != nil {
		return Policy{}, err
	}
	if !found {
		return loadPolicy(ctx, query, value.scope.TenantID, value.scope.Country)
	}
	if intent.Scope != value.scope || intent.ID != value.ID || intent.Offering.ID != value.Offering.ID || intent.Offering.ProviderID != value.Offering.ProviderID || intent.Policy.Country != value.scope.Country || intent.Policy.Version == "" || intent.Policy.CancellationCutoff < 0 || intent.Policy.MaximumFreeReschedules < 0 || intent.Policy.MaximumFreeReschedules > 10 {
		return Policy{}, ErrPolicyDenied
	}
	return intent.Policy, nil
}
