package fulfillment

import (
	"context"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
)

const maximumLocationAge = 15 * time.Minute
const dutyRequiredCode = "FULFILLMENT_DUTY_REQUIRED"

func dutyEndFingerprint(dutyID string, revision int64) string {
	if dutyID == "" {
		return digest(revision)
	}
	return digest(struct {
		DutyID   string
		Revision int64
	}{dutyID, revision})
}

func locationFingerprint(dutyID string, input LocationUpdate) string {
	if dutyID == "" {
		return digest(input)
	}
	return digest(struct {
		DutyID string
		Input  LocationUpdate
	}{dutyID, input})
}

func offlineLocationDutyID(payload map[string]any) (string, error) {
	raw, exists := payload["duty_id"]
	if !exists {
		return "", nil
	}
	id, ok := raw.(string)
	if !ok || !safeID(id) {
		return "", ErrInvalidRequest
	}
	return id, nil
}

func validLocationUpdate(input LocationUpdate) bool {
	return input.Sequence > 0 && validPoint(input.Point) && !math.IsNaN(input.AccuracyM) && !math.IsInf(input.AccuracyM, 0) && input.AccuracyM > 0 && input.AccuracyM <= 500 && !input.CapturedAt.IsZero()
}

// A delayed sample retains its original lifetime. Small device clock skew may
// be accepted, but cannot extend the lifetime beyond the server receipt TTL.
func locationWindow(now, captured time.Time, ttl time.Duration) (time.Time, time.Time, error) {
	captured = captured.UTC()
	if ttl <= 0 || ttl > maximumLocationAge {
		ttl = maximumLocationAge
	}
	expires := captured.Add(ttl)
	if bound := now.Add(ttl); expires.After(bound) {
		expires = bound
	}
	if captured.IsZero() || captured.After(now.Add(2*time.Minute)) || captured.Before(now.Add(-maximumLocationAge)) || !expires.After(now) {
		return time.Time{}, time.Time{}, ErrLocationStale
	}
	return captured, expires, nil
}

func locationFresh(value *RiderLocation, tenantID, country string, now time.Time) bool {
	return value != nil && value.tenantID == tenantID && value.country == country && value.CapturedAt != nil && !value.CapturedAt.IsZero() && !value.CapturedAt.After(now.Add(2*time.Minute)) && value.CapturedAt.After(now.Add(-maximumLocationAge)) && value.ExpiresAt.After(now)
}

// operationalDutyLocked is used only while the in-memory owner mutex is held.
func (service *Service) operationalDutyLocked(tenantID, country, riderID string) *DutySession {
	duty, rider := service.duty[riderID], service.riders[riderID]
	if duty == nil || duty.RiderID != riderID || duty.Status != "ACTIVE" || duty.tenantID != tenantID || duty.country != country ||
		rider == nil || rider.RiderID != riderID || rider.Status != RiderApproved || rider.tenantID != tenantID || rider.country != country {
		return nil
	}
	return duty
}

func (service *Service) operationalLocationLocked(tenantID, country, riderID string) *RiderLocation {
	duty, value := service.operationalDutyLocked(tenantID, country, riderID), service.locations[riderID]
	if duty == nil || value == nil || value.tenantID != tenantID || value.country != country || value.RiderID != riderID ||
		value.dutySessionID != duty.ID || value.CapturedAt == nil || value.CapturedAt.Before(duty.StartedAt) {
		return nil
	}
	return value
}

const operationalLocationSelect = `SELECT l.rider_identity_id::text,l.sequence,l.latitude,l.longitude,l.accuracy_m,l.captured_at,l.updated_at,l.expires_at,l.tenant_id::text,l.country,l.duty_session_id::text
	FROM fulfillment.operational_rider_locations l`

func scanOperationalLocation(row pgx.Row) (RiderLocation, error) {
	var value RiderLocation
	err := row.Scan(&value.RiderID, &value.Sequence, &value.Point.Latitude, &value.Point.Longitude, &value.AccuracyM,
		&value.CapturedAt, &value.UpdatedAt, &value.ExpiresAt, &value.tenantID, &value.country, &value.dutySessionID)
	return value, err
}

func loadOperationalLocation(ctx context.Context, query fulfillmentQuerier, tenantID, country, riderID string) (RiderLocation, error) {
	return scanOperationalLocation(query.QueryRow(ctx, operationalLocationSelect+`
		WHERE l.tenant_id=$1 AND l.country=$2 AND l.rider_identity_id=$3`, tenantID, country, riderID))
}

// The caller supplies a fixed SQL bind parameter for the same service clock
// used by locationFresh. The operational view verifies duty and rider scope.
func operationalLocationFreshAt(clockParameter string) string {
	return `l.expires_at>` + clockParameter + ` AND l.captured_at>` + clockParameter + `::timestamptz-interval '15 minutes'
		AND l.captured_at<=` + clockParameter + `::timestamptz+interval '2 minutes'`
}

func cloneLocation(value RiderLocation) RiderLocation {
	if value.CapturedAt != nil {
		captured := *value.CapturedAt
		value.CapturedAt = &captured
	}
	return value
}

func cloneDuty(value DutySession) DutySession {
	if value.EndedAt != nil {
		ended := *value.EndedAt
		value.EndedAt = &ended
	}
	return value
}
