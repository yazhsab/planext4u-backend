package fulfillment

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// DispatchRouting is returned by a trusted source adapter, never request JSON.
type DispatchRouting struct {
	FacilityID        string
	ReservationID     string
	SourceFingerprint string
	Snapshot          json.RawMessage
	DedicatedRiderIDs []string
	OfferedRiderIDs   []string
}

func (s *PostgresService) replayedQcommerceSeed(ctx context.Context, a Actor, seed TaskSeed) (DeliveryTask, bool, error) {
	v, e := loadPostgresTask(ctx, s.pool, a.TenantID, a.Country, seed.ID, false)
	if errors.Is(e, pgx.ErrNoRows) {
		return v, false, nil
	}
	if e != nil {
		return v, false, e
	}
	codeMatches := v.deliveryOTPHash == digest(seed.DeliveryOTP)
	if a.governedAuthorizationID != "" {
		withoutCode := seed
		withoutCode.DeliveryOTP = ""
		encoded, _ := json.Marshal(withoutCode)
		if e = s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM fulfillment.qcommerce_seed_authorizations WHERE id=$1 AND tenant_id=$2 AND country=$3 AND task_id=$4 AND task_created_at IS NOT NULL AND seed_payload=$5::jsonb)`, a.governedAuthorizationID, a.TenantID, a.Country, seed.ID, encoded).Scan(&codeMatches); e != nil {
			return v, false, e
		}
	}
	if v.FacilityID != seed.FacilityID || v.OrderID != seed.OrderID || v.ShipmentID != seed.ShipmentID || v.OrderType != seed.OrderType || v.RegionID != seed.RegionID || v.TerritoryID != seed.TerritoryID || v.ZoneID != seed.ZoneID || v.Pickup != seed.Pickup || v.Dropoff != seed.Dropoff || v.DistanceMeters != seed.DistanceMeters || v.Earning != seed.Earning || !reflect.DeepEqual(v.CODAmount, seed.CODAmount) || !codeMatches {
		return DeliveryTask{}, false, ErrConflict
	}
	var customer, counterparty string
	e = s.pool.QueryRow(ctx, `SELECT participant_identity_ids[1]::text,participant_identity_ids[2]::text FROM fulfillment.conversations WHERE tenant_id=$1 AND country=$2 AND order_id=$3 AND shipment_id IS NOT DISTINCT FROM NULLIF($4,'')::uuid`, a.TenantID, a.Country, seed.OrderID, seed.ShipmentID).Scan(&customer, &counterparty)
	if e != nil {
		return v, false, e
	}
	if customer != seed.CustomerID || counterparty != seed.CounterpartyID {
		return v, false, ErrForbidden
	}
	return v, true, nil
}
func (s *PostgresService) authorizeQcommerceRider(ctx context.Context, tx pgx.Tx, a Actor, t DeliveryTask) error {
	r, e := taskRouting(ctx, tx, a.TenantID, a.Country, t.ID)
	if e != nil || r == nil {
		return e
	}
	authority, ok := s.dispatchAuthority.(TransactionalDispatchAuthority)
	if !ok {
		return ErrSourceUnavailable
	}
	if e = authority.AuthorizeTaskRiderTx(ctx, tx, a, t, *r); e != nil {
		return e
	}
	eligible, e := availableTaskRiders(ctx, tx, a.TenantID, a.Country, t.ZoneID, []string{a.Subject}, s.Now(), s.newActivity)
	if e != nil {
		return e
	}
	if len(eligible) != 1 {
		return ErrForbidden
	}
	return nil
}
func (s *PostgresService) filterQcommerceTasks(ctx context.Context, a Actor, tasks []DeliveryTask, offers bool) ([]DeliveryTask, error) {
	out := make([]DeliveryTask, 0, len(tasks))
	for _, t := range tasks {
		r, e := taskRouting(ctx, s.pool, a.TenantID, a.Country, t.ID)
		if e != nil {
			return nil, e
		}
		if r == nil {
			out = append(out, t)
			continue
		}
		t.FacilityID = r.FacilityID
		if !offers {
			out = append(out, t)
			continue
		}
		member := false
		for _, id := range r.OfferedRiderIDs {
			if id == a.Subject {
				member = true
			}
		}
		if !member {
			continue
		}
		tx, e := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
		if e != nil {
			return nil, e
		}
		e = s.authorizeQcommerceRider(ctx, tx, a, t)
		if e != nil {
			tx.Rollback(ctx)
			if errors.Is(e, ErrForbidden) || errors.Is(e, ErrInvalidTransition) || errors.Is(e, ErrSourceUnavailable) {
				continue
			}
			return nil, e
		}
		if e = tx.Commit(ctx); e != nil {
			return nil, e
		}
		out = append(out, t)
	}
	return out, nil
}

type TransactionalDispatchAuthority interface {
	AuthorizeDispatchTx(context.Context, pgx.Tx, Actor, TaskSeed) (*DispatchRouting, error)
	RefreshDispatchTx(context.Context, pgx.Tx, Actor, DeliveryTask, DispatchRouting) (DispatchRouting, error)
	AuthorizeTaskRiderTx(context.Context, pgx.Tx, Actor, DeliveryTask, DispatchRouting) error
}

func taskRouting(ctx context.Context, q fulfillmentQuerier, t, c, task string) (*DispatchRouting, error) {
	var exists bool
	if e := q.QueryRow(ctx, `SELECT to_regclass('fulfillment.qcommerce_task_routes') IS NOT NULL`).Scan(&exists); e != nil {
		return nil, e
	}
	if !exists {
		return nil, nil
	}
	var r DispatchRouting
	e := q.QueryRow(ctx, `SELECT facility_id::text,reservation_id::text,source_fingerprint,routing_snapshot,dedicated_rider_ids::text[],offered_rider_ids::text[] FROM fulfillment.qcommerce_task_routes WHERE tenant_id=$1 AND country=$2 AND task_id=$3`, t, c, task).Scan(&r.FacilityID, &r.ReservationID, &r.SourceFingerprint, &r.Snapshot, &r.DedicatedRiderIDs, &r.OfferedRiderIDs)
	if errors.Is(e, pgx.ErrNoRows) {
		return nil, nil
	}
	return &r, e
}
func (s *PostgresService) taskIsolation(ctx context.Context, t, c, task string) (pgx.TxIsoLevel, error) {
	r, e := taskRouting(ctx, s.pool, t, c, task)
	if e != nil {
		return "", e
	}
	if r != nil {
		return pgx.ReadCommitted, nil
	}
	return pgx.Serializable, nil
}
func writeTaskRouting(ctx context.Context, tx pgx.Tx, a Actor, task DeliveryTask, r DispatchRouting, now time.Time) error {
	if !fulfillmentIsUUID(r.FacilityID) || !fulfillmentIsUUID(r.ReservationID) || len(r.SourceFingerprint) != 64 || !json.Valid(r.Snapshot) || len(r.DedicatedRiderIDs) == 0 || len(r.DedicatedRiderIDs) > 100 {
		return ErrSourceUnavailable
	}
	if _, e := tx.Exec(ctx, `INSERT INTO fulfillment.qcommerce_inventory_claims(reservation_id,tenant_id,country,order_id) VALUES($1,$2,$3,$4) ON CONFLICT(reservation_id) DO NOTHING`, r.ReservationID, a.TenantID, a.Country, task.OrderID); e != nil {
		return e
	}
	var belongs bool
	if e := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM fulfillment.qcommerce_inventory_claims WHERE reservation_id=$1 AND tenant_id=$2 AND country=$3 AND order_id=$4)`, r.ReservationID, a.TenantID, a.Country, task.OrderID).Scan(&belongs); e != nil {
		return e
	}
	if !belongs {
		return ErrForbidden
	}
	_, e := tx.Exec(ctx, `INSERT INTO fulfillment.qcommerce_task_routes(task_id,tenant_id,country,facility_id,reservation_id,order_id,source_fingerprint,routing_snapshot,dedicated_rider_ids,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9::uuid[],$10)`, task.ID, a.TenantID, a.Country, r.FacilityID, r.ReservationID, task.OrderID, r.SourceFingerprint, r.Snapshot, r.DedicatedRiderIDs, now)
	return e
}

type routingQuerier interface {
	fulfillmentQuerier
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

func availableTaskRiders(ctx context.Context, q routingQuerier, t, c, zone string, candidates []string, now time.Time, newActivity ...bool) ([]string, error) {
	activityClause := ""
	if len(newActivity) > 0 && newActivity[0] {
		activityClause = ` AND identity.participant_can_start_activity(p.tenant_id::text,p.country::text,p.rider_identity_id::text)`
	}
	rows, e := q.Query(ctx, `SELECT DISTINCT p.rider_identity_id::text FROM fulfillment.rider_profiles p
		JOIN fulfillment.operational_rider_locations l ON l.tenant_id=p.tenant_id AND l.country=p.country AND l.rider_identity_id=p.rider_identity_id
		JOIN fulfillment.duty_sessions d ON d.id=l.duty_session_id AND d.tenant_id=l.tenant_id AND d.country=l.country AND d.zone_id=$3
		WHERE p.tenant_id=$1 AND p.country=$2 AND p.rider_identity_id=ANY($4::uuid[])
		  AND p.status='APPROVED' AND p.bank_status='VERIFIED' AND $3=ANY(p.zones) AND `+operationalLocationFreshAt("$5")+`
		  AND identity.participant_is_operational(p.tenant_id::text,p.country::text,p.rider_identity_id::text)
		  AND EXISTS(SELECT 1 FROM identity.qcommerce_rider_subjects s WHERE s.tenant_id=p.tenant_id::text AND s.id=p.rider_identity_id::text)
		  AND (SELECT count(*) FROM fulfillment.delivery_tasks x WHERE x.tenant_id=p.tenant_id AND x.country=p.country
		       AND x.assigned_rider_identity_id=p.rider_identity_id AND x.status IN('ASSIGNED','PICKED_UP'))<p.max_concurrent`+activityClause+`
		ORDER BY p.rider_identity_id::text`, t, c, zone, candidates, now)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var id string
		if e = rows.Scan(&id); e != nil {
			return nil, e
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
func (s *PostgresService) publishQcommerceAudience(ctx context.Context, tx pgx.Tx, a Actor, task *DeliveryTask, now time.Time) error {
	r, e := taskRouting(ctx, tx, a.TenantID, a.Country, task.ID)
	if e != nil || r == nil {
		return e
	}
	authority, ok := s.dispatchAuthority.(TransactionalDispatchAuthority)
	if !ok {
		return ErrSourceUnavailable
	}
	updated, e := authority.RefreshDispatchTx(ctx, tx, a, *task, *r)
	if e != nil {
		return e
	}
	eligible, e := availableTaskRiders(ctx, tx, a.TenantID, a.Country, task.ZoneID, updated.DedicatedRiderIDs, now, s.newActivity)
	if e != nil {
		return e
	}
	if len(eligible) == 0 {
		return ErrSourceUnavailable
	}
	if _, e = tx.Exec(ctx, `UPDATE fulfillment.qcommerce_task_routes SET offered_rider_ids=$4::uuid[] WHERE tenant_id=$1 AND country=$2 AND task_id=$3`, a.TenantID, a.Country, task.ID, eligible); e != nil {
		return e
	}
	for _, rider := range eligible {
		id := uuid.NewSHA1(uuid.NameSpaceOID, []byte("qcommerce-offer:"+task.ID+":"+strconv.FormatInt(task.Revision+1, 10)+":"+rider)).String()
		if _, e = tx.Exec(ctx, `INSERT INTO fulfillment.qcommerce_offer_notifications(id,tenant_id,country,task_id,task_revision,rider_id,created_at,next_attempt_at) VALUES($1,$2,$3,$4,$5,$6,$7,$7) ON CONFLICT(task_id,task_revision,rider_id) DO NOTHING`, id, a.TenantID, a.Country, task.ID, task.Revision+1, rider, now); e != nil {
			return e
		}
	}
	task.FacilityID = r.FacilityID
	return nil
}
