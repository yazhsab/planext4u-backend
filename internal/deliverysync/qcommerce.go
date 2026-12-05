package deliverysync

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"sort"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/commercialgeo"
	"github.com/yazhsab/planext4u-backend/internal/fulfillment"
	"github.com/yazhsab/planext4u-backend/internal/inventory"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/qcommerce"
)

type QCommerceAuthority interface {
	AuthorizedPickupInTransaction(context.Context, pgx.Tx, commercialgeo.Scope, qcommerce.Route, string) (commercialgeo.Coordinates, error)
}

func (s *Service) SetQCommerceAuthority(a QCommerceAuthority) error {
	if a == nil {
		return fulfillment.ErrInvalidRequest
	}
	s.qcommerce = a
	return nil
}

func (s *Service) BuildQCommerceSeed(ctx context.Context, a fulfillment.Actor, customerID, orderID, shipmentID string, earning fulfillment.Money, otp string) (fulfillment.TaskSeed, error) {
	return s.buildQCommerceSeed(ctx, a, customerID, orderID, shipmentID, earning, otp, false)
}

// BuildAutomatedQCommerceSeed only derives source data. Actual creation still
// requires fulfillment's immutable governed authorization inside its write tx.
func (s *Service) BuildAutomatedQCommerceSeed(ctx context.Context, tenant, country, customerID, orderID, shipmentID string, earning fulfillment.Money, otp string) (fulfillment.TaskSeed, error) {
	return s.buildQCommerceSeed(ctx, fulfillment.Actor{TenantID: tenant, Country: country}, customerID, orderID, shipmentID, earning, otp, true)
}
func (s *Service) buildQCommerceSeed(ctx context.Context, a fulfillment.Actor, customerID, orderID, shipmentID string, earning fulfillment.Money, otp string, automated bool) (fulfillment.TaskSeed, error) {
	if !a.MFAVerified && !automated {
		return fulfillment.TaskSeed{}, fulfillment.ErrMFARequired
	}
	allowed := false
	for _, r := range a.Roles {
		if r == "DISPATCH" || r == "OPS_ADMIN" || r == "SUPER_ADMIN" {
			allowed = true
		}
	}
	if !allowed && !automated {
		return fulfillment.TaskSeed{}, fulfillment.ErrForbidden
	}
	o, e := s.products.Get(order.Scope{TenantID: a.TenantID, Country: a.Country, CustomerID: customerID}, orderID)
	if e != nil {
		return fulfillment.TaskSeed{}, e
	}
	r := o.Snapshot.QCommerceRoute
	if r == nil || o.Snapshot.FulfillmentMode != "Q_COMMERCE" || r.CustomerID != customerID || r.TenantID != a.TenantID || r.Country != a.Country {
		return fulfillment.TaskSeed{}, fulfillment.ErrInvalidRequest
	}
	counterparty := ""
	due := o.Snapshot.Total
	if len(o.Shipments) > 0 {
		sh, found := findShipment(o, shipmentID)
		if !found || sh.Status != order.StatusReadyForHandover {
			return fulfillment.TaskSeed{}, fulfillment.ErrInvalidTransition
		}
		counterparty = sh.VendorID
		due = sh.AmountDue
	} else {
		if shipmentID != "" || o.Status != order.StatusReadyForHandover || len(o.Snapshot.Lines) == 0 {
			return fulfillment.TaskSeed{}, fulfillment.ErrInvalidTransition
		}
		counterparty = o.Snapshot.Lines[0].VendorID
	}
	if earning.Currency != due.Currency || earning.AmountMinor <= 0 {
		return fulfillment.TaskSeed{}, fulfillment.ErrInvalidRequest
	}
	territory, e := dispatchTerritoryFor(ctx, s.qcommerceSources, a.TenantID, a.Country, r.PostalCode, r.Facility.Coordinates, r.Destination.Coordinates, "")
	if e != nil {
		return fulfillment.TaskSeed{}, e
	}
	id := uuid.NewSHA1(uuid.NameSpaceOID, []byte("qcommerce-task:"+a.TenantID+":"+a.Country+":"+orderID+":"+shipmentID)).String()
	distance := r.DistanceMeters
	seed := fulfillment.TaskSeed{ID: id, FacilityID: r.Facility.ID, OrderID: orderID, ShipmentID: shipmentID, OrderType: "PRODUCT", RegionID: territory.RegionID, TerritoryID: territory.ID, ZoneID: r.PostalCode, Pickup: fulfillment.Stop{Label: r.Facility.Name, AddressToken: "qcommerce-" + r.Facility.ID, Point: fulfillment.Point{Latitude: float64(r.Facility.Coordinates.Latitude) / 1e6, Longitude: float64(r.Facility.Coordinates.Longitude) / 1e6}}, Dropoff: fulfillment.Stop{Label: o.Snapshot.Address.Label, AddressToken: o.Snapshot.Address.AddressID, Point: fulfillment.Point{Latitude: float64(r.Destination.Coordinates.Latitude) / 1e6, Longitude: float64(r.Destination.Coordinates.Longitude) / 1e6}}, DistanceMeters: int(distance), Earning: earning, DeliveryOTP: otp, CustomerID: customerID, CounterpartyID: counterparty}
	if o.Snapshot.PaymentMethod == "COD" {
		seed.CODAmount = &fulfillment.Money{AmountMinor: due.AmountMinor, Currency: due.Currency}
	}
	return seed, nil
}

func loadQcommerceSource(ctx context.Context, tx pgx.Tx, a fulfillment.Actor, seed fulfillment.TaskSeed) (order.Order, error) {
	if _, e := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1,0))`, "qcommerce-order:"+a.TenantID+":"+a.Country+":"+seed.OrderID); e != nil {
		return order.Order{}, e
	}
	var o order.Order
	var raw []byte
	e := tx.QueryRow(ctx, `SELECT id::text,status,revision,checkout_snapshot FROM ordering.qcommerce_dispatch_orders WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3 AND id=$4`, a.TenantID, a.Country, seed.CustomerID, seed.OrderID).Scan(&o.ID, &o.Status, &o.Revision, &raw)
	if e == pgx.ErrNoRows {
		return o, fulfillment.ErrForbidden
	}
	if e != nil {
		return o, e
	}
	if e = json.Unmarshal(raw, &o.Snapshot); e != nil {
		return o, e
	}
	rows, e := tx.Query(ctx, `SELECT state_snapshot FROM ordering.qcommerce_dispatch_shipments WHERE tenant_id=$1 AND country=$2 AND order_id=$3 AND customer_identity_id=$4 ORDER BY id`, a.TenantID, a.Country, seed.OrderID, seed.CustomerID)
	if e != nil {
		return o, e
	}
	defer rows.Close()
	for rows.Next() {
		var b []byte
		var sh order.Shipment
		if e = rows.Scan(&b); e == nil {
			e = json.Unmarshal(b, &sh)
		}
		if e != nil {
			return o, e
		}
		o.Shipments = append(o.Shipments, sh)
	}
	return o, rows.Err()
}
func matchesRouteLines(a, b []inventory.Line) bool {
	if len(a) != len(b) {
		return false
	}
	x := append([]inventory.Line{}, a...)
	y := append([]inventory.Line{}, b...)
	sort.Slice(x, func(i, j int) bool { return x[i].VariantID < x[j].VariantID })
	sort.Slice(y, func(i, j int) bool { return y[i].VariantID < y[j].VariantID })
	for i := range x {
		if x[i] != y[i] {
			return false
		}
	}
	return true
}
func (s *Service) authorizeQcommerceSource(ctx context.Context, tx pgx.Tx, a fulfillment.Actor, seed fulfillment.TaskSeed, allowAssigned bool) (*fulfillment.DispatchRouting, error) {
	o, e := loadQcommerceSource(ctx, tx, a, seed)
	if e != nil {
		return nil, e
	}
	r := o.Snapshot.QCommerceRoute
	if o.Snapshot.FulfillmentMode != "Q_COMMERCE" && r == nil {
		if seed.FacilityID != "" {
			return nil, fulfillment.ErrForbidden
		}
		return nil, nil
	}
	if s.qcommerce == nil || r == nil || r.Fingerprint == "" || o.Snapshot.FulfillmentMode != "Q_COMMERCE" || seed.FacilityID != r.Facility.ID || r.TenantID != a.TenantID || r.Country != a.Country || r.CustomerID != seed.CustomerID || r.Destination.AddressID != o.Snapshot.Address.AddressID || seed.ZoneID != r.PostalCode {
		return nil, fulfillment.ErrForbidden
	}
	status := o.Status
	due := o.Snapshot.Total
	if len(o.Shipments) > 0 {
		sh, found := findShipment(o, seed.ShipmentID)
		if !found || sh.VendorID != seed.CounterpartyID {
			return nil, fulfillment.ErrForbidden
		}
		status = sh.Status
		due = sh.AmountDue
	} else {
		if seed.ShipmentID != "" || len(o.Snapshot.Lines) == 0 {
			return nil, fulfillment.ErrForbidden
		}
		for _, l := range o.Snapshot.Lines {
			if l.VendorID != seed.CounterpartyID {
				return nil, fulfillment.ErrForbidden
			}
		}
	}
	if status != order.StatusReadyForHandover && !(allowAssigned && status == order.StatusAssigned) {
		return nil, fulfillment.ErrInvalidTransition
	}
	if e = checkCashSeed(o.Snapshot.PaymentMethod, due, seed); e != nil {
		return nil, e
	}
	var facilityID, reference, state string
	var held []byte
	e = tx.QueryRow(ctx, `SELECT facility_id::text,order_reference,state,lines FROM inventory.qcommerce_dispatch_reservations WHERE tenant_id=$1 AND country=$2 AND id=$3`, a.TenantID, a.Country, o.Snapshot.ReservationID).Scan(&facilityID, &reference, &state, &held)
	if e == pgx.ErrNoRows {
		return nil, fulfillment.ErrForbidden
	}
	if e != nil {
		return nil, e
	}
	var heldLines []struct {
		VariantID string `json:"variant_id"`
		Quantity  int    `json:"quantity"`
		Restocked int    `json:"restocked_quantity"`
	}
	if json.Unmarshal(held, &heldLines) != nil {
		return nil, fulfillment.ErrForbidden
	}
	lines := []inventory.Line{}
	remaining := map[string]int{}
	for _, l := range heldLines {
		if l.Restocked < 0 || l.Restocked > l.Quantity {
			return nil, fulfillment.ErrForbidden
		}
		lines = append(lines, inventory.Line{VariantID: l.VariantID, Quantity: l.Quantity})
		remaining[l.VariantID] = l.Quantity - l.Restocked
	}
	if state != "COMMITTED" || facilityID != r.Facility.ID || reference != o.Snapshot.CheckoutReference || !matchesRouteLines(lines, r.Lines) {
		return nil, fulfillment.ErrForbidden
	}
	required := o.Snapshot.Lines
	if len(o.Shipments) > 0 {
		sh, _ := findShipment(o, seed.ShipmentID)
		required = sh.Lines
	}
	for _, line := range required {
		if remaining[line.VariantID] < line.Quantity {
			return nil, fulfillment.ErrForbidden
		}
	}
	wantPickup := fulfillment.Point{Latitude: float64(r.Facility.Coordinates.Latitude) / 1e6, Longitude: float64(r.Facility.Coordinates.Longitude) / 1e6}
	wantDrop := fulfillment.Point{Latitude: float64(r.Destination.Coordinates.Latitude) / 1e6, Longitude: float64(r.Destination.Coordinates.Longitude) / 1e6}
	distance := int(r.DistanceMeters)
	if seed.Pickup.Point != wantPickup || seed.Dropoff.Point != wantDrop || seed.Pickup.AddressToken != "qcommerce-"+r.Facility.ID || seed.Dropoff.AddressToken != r.Destination.AddressID || seed.DistanceMeters != distance || math.IsNaN(seed.Pickup.Point.Latitude) {
		return nil, fulfillment.ErrForbidden
	}
	riders := []string{}
	for _, rid := range r.Facility.RiderIDs {
		if _, e = s.qcommerce.AuthorizedPickupInTransaction(ctx, tx, commercialgeo.Scope{TenantID: a.TenantID, Country: a.Country, CustomerID: seed.CustomerID}, *r, rid); e != nil {
			if errors.Is(e, qcommerce.ErrUnavailable) || errors.Is(e, qcommerce.ErrForbidden) {
				continue
			}
			if errors.Is(e, qcommerce.ErrConflict) {
				return nil, fulfillment.ErrSourceUnavailable
			}
			return nil, e
		}
		riders = append(riders, rid)
	}
	if len(riders) == 0 {
		return nil, fulfillment.ErrSourceUnavailable
	}
	territory, e := dispatchTerritoryFor(ctx, tx, a.TenantID, a.Country, r.PostalCode, r.Facility.Coordinates, r.Destination.Coordinates, seed.TerritoryID)
	if e != nil {
		return nil, e
	}
	if territory.RegionID != seed.RegionID {
		return nil, fulfillment.ErrForbidden
	}
	b, _ := json.Marshal(r)
	return &fulfillment.DispatchRouting{FacilityID: r.Facility.ID, ReservationID: o.Snapshot.ReservationID, SourceFingerprint: r.Fingerprint, Snapshot: b, DedicatedRiderIDs: riders}, nil
}
func (s *Service) AuthorizeDispatchTx(ctx context.Context, tx pgx.Tx, a fulfillment.Actor, seed fulfillment.TaskSeed) (*fulfillment.DispatchRouting, error) {
	if seed.OrderType != "PRODUCT" {
		if seed.FacilityID != "" {
			return nil, fulfillment.ErrForbidden
		}
		return nil, nil
	}
	if seed.FacilityID == "" {
		// ValidateDispatch already rejects a missing facility for an immutable
		// Q-commerce source. Legacy standard tasks need no new-schema read.
		return nil, nil
	}
	return s.authorizeQcommerceSource(ctx, tx, a, seed, false)
}
func seedFromTask(ctx context.Context, tx pgx.Tx, a fulfillment.Actor, t fulfillment.DeliveryTask, r fulfillment.DispatchRouting) (fulfillment.TaskSeed, error) {
	var customer, counterparty string
	e := tx.QueryRow(ctx, `SELECT participant_identity_ids[1]::text,participant_identity_ids[2]::text FROM fulfillment.conversations WHERE tenant_id=$1 AND country=$2 AND order_id=$3 AND shipment_id IS NOT DISTINCT FROM NULLIF($4,'')::uuid`, a.TenantID, a.Country, t.OrderID, t.ShipmentID).Scan(&customer, &counterparty)
	if e != nil {
		return fulfillment.TaskSeed{}, e
	}
	return fulfillment.TaskSeed{ID: t.ID, FacilityID: r.FacilityID, OrderID: t.OrderID, ShipmentID: t.ShipmentID, OrderType: t.OrderType, CustomerID: customer, CounterpartyID: counterparty, RegionID: t.RegionID, TerritoryID: t.TerritoryID, ZoneID: t.ZoneID, Pickup: t.Pickup, Dropoff: t.Dropoff, DistanceMeters: t.DistanceMeters, Earning: t.Earning, CODAmount: t.CODAmount}, nil
}
func (s *Service) RefreshDispatchTx(ctx context.Context, tx pgx.Tx, a fulfillment.Actor, t fulfillment.DeliveryTask, r fulfillment.DispatchRouting) (fulfillment.DispatchRouting, error) {
	seed, e := seedFromTask(ctx, tx, a, t, r)
	if e != nil {
		return r, e
	}
	fresh, e := s.authorizeQcommerceSource(ctx, tx, a, seed, true)
	if e != nil {
		return r, e
	}
	if fresh == nil || fresh.SourceFingerprint != r.SourceFingerprint || fresh.ReservationID != r.ReservationID {
		return r, fulfillment.ErrForbidden
	}
	return *fresh, nil
}
func (s *Service) AuthorizeTaskRiderTx(ctx context.Context, tx pgx.Tx, a fulfillment.Actor, t fulfillment.DeliveryTask, r fulfillment.DispatchRouting) error {
	member := false
	for _, id := range r.OfferedRiderIDs {
		if id == a.Subject {
			member = true
		}
	}
	if !member {
		return fulfillment.ErrForbidden
	}
	fresh, e := s.RefreshDispatchTx(ctx, tx, a, t, r)
	if e != nil {
		return e
	}
	for _, id := range fresh.DedicatedRiderIDs {
		if id == a.Subject {
			return nil
		}
	}
	return fulfillment.ErrForbidden
}
