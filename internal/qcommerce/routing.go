package qcommerce

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"sort"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/commercialgeo"
	"github.com/yazhsab/planext4u-backend/internal/inventory"
)

func (s *Service) ResolveRoute(ctx context.Context, scope commercialgeo.Scope, decisions []commercialgeo.Decision, lines []inventory.Line) (Route, error) {
	if ctx == nil || len(decisions) == 0 || len(decisions) > 1000 {
		return Route{}, ErrInvalid
	}
	tx, e := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if e != nil {
		return Route{}, e
	}
	defer tx.Rollback(ctx)
	if e = s.geo.ValidateInTransaction(ctx, tx, scope, decisions); e != nil {
		return Route{}, e
	}
	if e = lock(ctx, tx, scope.TenantID, false); e != nil {
		return Route{}, e
	}
	lines, e = normalize(lines)
	if e != nil {
		return Route{}, e
	}
	r, e := s.resolve(ctx, tx, scope, decisions, lines, "")
	if e != nil {
		return Route{}, e
	}
	return r, tx.Commit(ctx)
}
func (s *Service) resolve(ctx context.Context, tx pgx.Tx, scope commercialgeo.Scope, decisions []commercialgeo.Decision, lines []inventory.Line, selected string) (Route, error) {
	if len(decisions) == 0 {
		return Route{}, ErrInvalid
	}
	destination := decisions[0].Delivery
	byVendor := map[string]bool{}
	for _, d := range decisions {
		if !d.Enforced || d.PolicyVersion != commercialgeo.Version || d.TenantID != scope.TenantID || d.Country != scope.Country || d.CustomerID != scope.CustomerID || d.Delivery.AddressID != destination.AddressID || d.Delivery.AddressFingerprint != destination.AddressFingerprint {
			return Route{}, ErrConflict
		}
		byVendor[d.Vendor.VendorID] = true
	}
	// Products are resolved from a published owner-controlled catalog, not a
	// caller's claimed variant/vendor mapping. A duplicate published variant is
	// ambiguous authority and cannot be routed.
	products := []ProductAuthority{}
	for _, l := range lines {
		p, e := product(ctx, tx, scope.TenantID, scope.Country, l.VariantID)
		if e != nil {
			return Route{}, e
		}
		if !byVendor[p.VendorID] {
			return Route{}, ErrConflict
		}
		products = append(products, p)
	}
	var postalCode string
	e := tx.QueryRow(ctx, `SELECT postal_code FROM commerce.geographic_address_authority WHERE id=$1 AND tenant_id=$2 AND country=$3 AND customer_identity_id=$4 AND revision=$5 AND active AND serviceable`, destination.AddressID, scope.TenantID, scope.Country, scope.CustomerID, destination.AddressRevision).Scan(&postalCode)
	if e == pgx.ErrNoRows {
		return Route{}, ErrUnavailable
	}
	if e != nil {
		return Route{}, e
	}
	postalCode = postal(postalCode)
	q := `SELECT snapshot FROM inventory.facilities WHERE tenant_id=$1 AND country=$2 AND active AND ($3='' OR id::text=$3) ORDER BY id LIMIT 501`
	rows, e := tx.Query(ctx, q, scope.TenantID, scope.Country, selected)
	if e != nil {
		return Route{}, e
	}
	facilities := []Facility{}
	for rows.Next() {
		var raw []byte
		var f Facility
		if e = rows.Scan(&raw); e == nil {
			e = json.Unmarshal(raw, &f)
		}
		if e != nil {
			rows.Close()
			return Route{}, e
		}
		facilities = append(facilities, f)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return Route{}, e
	}
	if len(facilities) > 500 {
		return Route{}, ErrUnavailable
	}
	bestDistance := math.Inf(1)
	var best Route
	found := false
	for _, f := range facilities {
		r, dist, e := s.routeAt(ctx, tx, scope, decisions, lines, products, destination, postalCode, f)
		if errors.Is(e, ErrUnavailable) {
			continue
		}
		if e != nil {
			return Route{}, e
		}
		if !found || dist < bestDistance || dist == bestDistance && f.ID < best.Facility.ID {
			found = true
			bestDistance = dist
			best = r
		}
	}
	if !found {
		return Route{}, ErrUnavailable
	}
	best.Fingerprint = hash(best)
	return best, nil
}
func (s *Service) routeAt(ctx context.Context, tx pgx.Tx, scope commercialgeo.Scope, decisions []commercialgeo.Decision, lines []inventory.Line, products []ProductAuthority, destination commercialgeo.DeliveryLocation, code string, f Facility) (Route, float64, error) {
	if !f.Active || !s.clock().UTC().Before(f.ValidUntil) || f.RadiusMeters < 1 || len(f.RiderIDs) == 0 {
		return Route{}, 0, ErrUnavailable
	}
	if f.ParentID != "" {
		p, e := facility(ctx, tx, scope.TenantID, scope.Country, f.ParentID)
		if e != nil {
			return Route{}, 0, e
		}
		if p.Kind != "WAREHOUSE" || !p.Active || !s.clock().UTC().Before(p.ValidUntil) {
			return Route{}, 0, ErrUnavailable
		}
		f.ParentRevision = p.Revision
	}
	postalFound := false
	for _, p := range f.PostalCodes {
		if p == code {
			postalFound = true
		}
	}
	if !postalFound {
		return Route{}, 0, ErrUnavailable
	}
	path, e := commercialgeo.GeographyPathInTransaction(ctx, tx, scope.TenantID, scope.Country, f.CityID)
	if e != nil {
		return Route{}, 0, ErrUnavailable
	}
	// The current canonical postal assignment is rechecked even when an old
	// attestation's district still exists after an organizational revision.
	var mapped bool
	e = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM configuration.geography_postal_codes WHERE tenant_id=$1 AND country=$2 AND postal_code=$3 AND node_id=$4)`, scope.TenantID, scope.Country, code, f.CityID).Scan(&mapped)
	if e != nil {
		return Route{}, 0, e
	}
	if !mapped {
		return Route{}, 0, ErrUnavailable
	}
	dist, e := commercialgeo.GreatCircleDistanceMeters(f.Coordinates, destination.Coordinates)
	if e != nil {
		return Route{}, 0, ErrUnavailable
	}
	if dist > float64(f.RadiusMeters) {
		return Route{}, 0, ErrUnavailable
	}
	if e = stocked(ctx, tx, scope.TenantID, scope.Country, f.ID, lines); e != nil {
		return Route{}, 0, e
	}
	riders := []RiderAuthority{}
	for _, id := range f.RiderIDs {
		r, e := rider(ctx, tx, scope.TenantID, scope.Country, id, code, s.newActivity)
		if errors.Is(e, ErrUnavailable) {
			continue
		}
		if e != nil {
			return Route{}, 0, e
		}
		riders = append(riders, r)
	}
	if len(riders) == 0 {
		return Route{}, 0, ErrUnavailable
	}
	sort.Slice(riders, func(i, j int) bool { return riders[i].RiderID < riders[j].RiderID })
	return Route{TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID, Facility: f, Destination: destination, PostalCode: code, CommercialDecisions: decisions, GeographyPath: path, Lines: lines, Products: products, Riders: riders, DistanceMeters: int64(math.Ceil(dist))}, dist, nil
}

// One SQL statement observes the entire facility basket and its ledger under
// one MVCC snapshot. Concurrent reserves cannot cause false reconciliation
// alarms by committing between a balance read and a separate ledger read.
func stocked(ctx context.Context, tx pgx.Tx, t, c, f string, lines []inventory.Line) error {
	ids := []string{}
	want := map[string]int{}
	for _, l := range lines {
		ids = append(ids, l.VariantID)
		want[l.VariantID] = l.Quantity
	}
	rows, e := tx.Query(ctx, `SELECT s.variant_id::text,s.available_quantity,COALESCE(l.total,0) FROM inventory.facility_stock s LEFT JOIN LATERAL(SELECT sum(delta) total FROM inventory.facility_stock_ledger l WHERE l.tenant_id=s.tenant_id AND l.country=s.country AND l.facility_id=s.facility_id AND l.variant_id=s.variant_id) l ON true WHERE s.tenant_id=$1 AND s.country=$2 AND s.facility_id=$3 AND s.variant_id=ANY($4::uuid[]) ORDER BY s.variant_id`, t, c, f, ids)
	if e != nil {
		return e
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var id string
		var available, ledger int64
		if e = rows.Scan(&id, &available, &ledger); e != nil {
			return e
		}
		if available != ledger {
			return ErrConflict
		}
		if available < int64(want[id]) {
			return ErrUnavailable
		}
		count++
	}
	if e = rows.Err(); e != nil {
		return e
	}
	if count != len(lines) {
		return ErrUnavailable
	}
	return nil
}

// ValidateInTransaction binds explicit Q_COMMERCE selection to a fixed facility
// and immutable quote terms. It never switches to another hub when stock moves.
// The caller must bind Lines and CommercialDecisions to its own quote contents.
func (s *Service) ValidateInTransaction(ctx context.Context, tx pgx.Tx, scope commercialgeo.Scope, r Route) error {
	if ctx == nil || tx == nil || r.TenantID != scope.TenantID || r.Country != scope.Country || r.CustomerID != scope.CustomerID || !id(r.Facility.ID) || r.Fingerprint == "" {
		return ErrConflict
	}
	old := r
	old.Fingerprint = ""
	if hash(old) != r.Fingerprint {
		return ErrConflict
	}
	if e := s.geo.ValidateInTransaction(ctx, tx, scope, r.CommercialDecisions); e != nil {
		return e
	}
	if e := lock(ctx, tx, scope.TenantID, false); e != nil {
		return e
	}
	lines, e := normalize(r.Lines)
	if e != nil {
		return e
	}
	fresh, e := s.resolve(ctx, tx, scope, r.CommercialDecisions, lines, r.Facility.ID)
	if e != nil {
		return e
	}
	if fresh.Fingerprint != r.Fingerprint {
		return ErrConflict
	}
	return nil
}

// AuthorizedPickup checks an accepted route before creating a dispatch task.
// Existing task lifecycle and actual rider duty/capacity remain fulfillment's
// authority. The order adapter must bind this Route to its stored reservation.
func (s *Service) AuthorizedPickup(ctx context.Context, scope commercialgeo.Scope, r Route, riderID string) (commercialgeo.Coordinates, error) {
	if ctx == nil {
		return commercialgeo.Coordinates{}, ErrInvalid
	}
	tx, e := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if e != nil {
		return commercialgeo.Coordinates{}, e
	}
	defer tx.Rollback(ctx)
	point, e := s.AuthorizedPickupInTransaction(ctx, tx, scope, r, riderID)
	if e != nil {
		return point, e
	}
	return point, tx.Commit(ctx)
}

// AuthorizedPickupInTransaction retains revocation locks through the actual
// dispatch authorization commit. The source adapter binds Route to its order
// and inventory reservation; fulfillment still checks actual duty and capacity.
func (s *Service) AuthorizedPickupInTransaction(ctx context.Context, tx pgx.Tx, scope commercialgeo.Scope, r Route, riderID string) (commercialgeo.Coordinates, error) {
	if ctx == nil || !id(riderID) || r.TenantID != scope.TenantID || r.Country != scope.Country || r.CustomerID != scope.CustomerID {
		return commercialgeo.Coordinates{}, ErrForbidden
	}
	old := r
	old.Fingerprint = ""
	if hash(old) != r.Fingerprint {
		return commercialgeo.Coordinates{}, ErrConflict
	}
	if tx == nil {
		return commercialgeo.Coordinates{}, ErrInvalid
	}
	var isolation string
	if e := tx.QueryRow(ctx, `SHOW transaction_isolation`).Scan(&isolation); e != nil {
		return commercialgeo.Coordinates{}, e
	}
	if isolation != "read committed" {
		return commercialgeo.Coordinates{}, ErrInvalid
	}
	var e error
	if e = lock(ctx, tx, scope.TenantID, false); e != nil {
		return commercialgeo.Coordinates{}, e
	}
	f, e := facility(ctx, tx, scope.TenantID, scope.Country, r.Facility.ID)
	if e != nil {
		return commercialgeo.Coordinates{}, e
	}
	if !f.Active || f.Revision != r.Facility.Revision || !s.clock().UTC().Before(f.ValidUntil) {
		return commercialgeo.Coordinates{}, ErrConflict
	}
	if f.ParentID != "" {
		p, e := facility(ctx, tx, scope.TenantID, scope.Country, f.ParentID)
		if e != nil {
			return commercialgeo.Coordinates{}, e
		}
		if !p.Active || p.Revision != r.Facility.ParentRevision || !s.clock().UTC().Before(p.ValidUntil) {
			return commercialgeo.Coordinates{}, ErrConflict
		}
	}
	assigned := false
	for _, id := range f.RiderIDs {
		if id == riderID {
			assigned = true
		}
	}
	if !assigned {
		return commercialgeo.Coordinates{}, ErrForbidden
	}
	if _, e = rider(ctx, tx, scope.TenantID, scope.Country, riderID, r.PostalCode, s.newActivity); e != nil {
		return commercialgeo.Coordinates{}, e
	}
	return f.Coordinates, nil
}
func (s *Service) Workspace(ctx context.Context, t, c string) (Workspace, error) {
	w := Workspace{Country: c, Facilities: []Facility{}, Stock: []Stock{}}
	if ctx == nil || !scope(t, c) {
		return w, ErrForbidden
	}
	tx, e := s.pool.Begin(ctx)
	if e != nil {
		return w, e
	}
	defer tx.Rollback(ctx)
	if e = lock(ctx, tx, t, false); e != nil {
		return w, e
	}
	rows, e := tx.Query(ctx, `SELECT snapshot FROM inventory.facilities WHERE tenant_id=$1 AND country=$2 ORDER BY id LIMIT 501`, t, c)
	if e != nil {
		return w, e
	}
	for rows.Next() {
		var raw []byte
		var f Facility
		if e = rows.Scan(&raw); e == nil {
			e = json.Unmarshal(raw, &f)
		}
		if e != nil {
			rows.Close()
			return w, e
		}
		w.Facilities = append(w.Facilities, f)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return w, e
	}
	if len(w.Facilities) > 500 {
		w.Facilities = w.Facilities[:500]
		w.HasMore = true
	}
	rows, e = tx.Query(ctx, `SELECT s.facility_id::text,s.variant_id::text,s.available_quantity,s.revision,s.available_quantity=COALESCE(l.total,0) FROM inventory.facility_stock s LEFT JOIN LATERAL(SELECT sum(delta) total FROM inventory.facility_stock_ledger l WHERE l.tenant_id=s.tenant_id AND l.country=s.country AND l.facility_id=s.facility_id AND l.variant_id=s.variant_id) l ON true WHERE s.tenant_id=$1 AND s.country=$2 ORDER BY s.facility_id,s.variant_id LIMIT 1001`, t, c)
	if e != nil {
		return w, e
	}
	for rows.Next() {
		var v Stock
		if e = rows.Scan(&v.FacilityID, &v.VariantID, &v.Available, &v.Revision, &v.Reconciled); e != nil {
			rows.Close()
			return w, e
		}
		w.Stock = append(w.Stock, v)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return w, e
	}
	if len(w.Stock) > 1000 {
		w.Stock = w.Stock[:1000]
		w.HasMore = true
	}
	return w, tx.Commit(ctx)
}
