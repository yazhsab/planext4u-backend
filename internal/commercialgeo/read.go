package commercialgeo

import (
	"context"
	"encoding/json"
	"math"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/financial"
)

func (s *Service) Resolve(ctx context.Context, scope Scope, vendorID, addressID, tier, policyVersion string) (Decision, error) {
	if ctx == nil || !scopeOK(scope.TenantID, scope.Country) || !id(scope.CustomerID) || !id(vendorID) || !id(addressID) || policyVersion == "" {
		return Decision{}, ErrInvalid
	}
	if policyVersion != Version {
		return Decision{PolicyVersion: policyVersion}, nil
	}
	tx, e := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if e != nil {
		return Decision{}, e
	}
	defer tx.Rollback(ctx)
	if e = locks(ctx, tx, scope.TenantID, false); e != nil {
		return Decision{}, e
	}
	d, e := s.resolve(ctx, tx, scope, vendorID, addressID, tier)
	if e != nil {
		return d, e
	}
	if e = tx.Commit(ctx); e != nil {
		return Decision{}, e
	}
	return d, nil
}
func (s *Service) resolve(ctx context.Context, q query, scope Scope, vendorID, addressID, tier string) (Decision, error) {
	if !knownTier(tier) {
		return Decision{}, ErrInvalid
	}
	v, e := getVendor(ctx, q, scope.TenantID, scope.Country, vendorID)
	if e != nil {
		return Decision{}, e
	}
	a, e := getDelivery(ctx, q, scope.TenantID, scope.Country, addressID)
	if e != nil {
		return Decision{}, e
	}
	now := s.clock().UTC()
	if v.VendorID != vendorID || a.AddressID != addressID || a.CustomerID != scope.CustomerID || v.Revision < 1 || a.Revision < 1 || !v.Active || !a.Active || !now.Before(v.ValidUntil) || !now.Before(a.ValidUntil) || !validCoordinates(v.Coordinates) || !validCoordinates(a.Coordinates) || !evidenceOK(v.EvidenceReference) || !evidenceOK(a.EvidenceReference) {
		return Decision{}, ErrIncomplete
	}
	if v.Tier != tier {
		return Decision{}, ErrConflict
	}
	r, e := s.vendorAuthority(ctx, q, scope.TenantID, scope.Country, vendorID)
	if e != nil {
		return Decision{}, e
	}
	if r != v.ApplicationRevision {
		return Decision{}, ErrConflict
	}
	ar, fp, code, e := s.addressAuthority(ctx, q, scope, addressID)
	if e != nil {
		return Decision{}, e
	}
	if ar != a.AddressRevision || fp != a.AddressFingerprint {
		return Decision{}, ErrConflict
	}
	if e = postalCity(ctx, q, scope.TenantID, scope.Country, code, a.CityID); e != nil {
		return Decision{}, e
	}
	vp, e := path(ctx, q, scope.TenantID, scope.Country, v.CityID)
	if e != nil {
		return Decision{}, e
	}
	ap, e := path(ctx, q, scope.TenantID, scope.Country, a.CityID)
	if e != nil {
		return Decision{}, e
	}
	states, e := assignedStates(ctx, q, scope.TenantID, scope.Country, v.StateIDs)
	if e != nil {
		return Decision{}, e
	}
	dist := distance(v.Coordinates, a.Coordinates)
	d := Decision{Enforced: true, PolicyVersion: Version, TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID, Vendor: v, Delivery: a, VendorPath: vp, DeliveryPath: ap, AssignedStates: states, DistanceMeters: int64(math.Ceil(dist))}
	eligible := false
	switch tier {
	case "LOCAL_BASIC", "LOCAL_STANDARD", "LOCAL_PREMIUM":
		for _, t := range financial.VendorTiers() {
			if t.Name == tier {
				d.RadiusMeters = t.RadiusMeters
			}
		}
		eligible = dist <= float64(d.RadiusMeters)
	case "PAN_INDIA_BRONZE":
		d.VendorDistrict, e = district(ctx, q, scope.TenantID, scope.Country, v.CityID, vp[2].ID)
		if e != nil {
			return Decision{}, e
		}
		d.DeliveryDistrict, e = district(ctx, q, scope.TenantID, scope.Country, a.CityID, ap[2].ID)
		if e != nil {
			return Decision{}, e
		}
		eligible = d.VendorDistrict.ID == d.DeliveryDistrict.ID
	case "PAN_INDIA_SILVER":
		eligible = vp[2].ID == ap[2].ID
	case "PAN_INDIA_GOLD":
		if vp[2].ZoneCode == "" || ap[2].ZoneCode == "" {
			return Decision{}, ErrIncomplete
		}
		eligible = vp[2].ZoneCode == ap[2].ZoneCode
	case "PAN_INDIA_PLATINUM":
		if len(states) < 2 {
			return Decision{}, ErrIncomplete
		}
		origin := false
		for _, g := range states {
			if g.ID == vp[2].ID {
				origin = true
			}
			if g.ID == ap[2].ID {
				eligible = true
			}
		}
		if !origin {
			return Decision{}, ErrIncomplete
		}
	case "PAN_INDIA_DIAMOND":
		eligible = vp[1].ID == ap[1].ID
	}
	if tier != "PAN_INDIA_PLATINUM" && len(states) != 0 {
		return Decision{}, ErrIncomplete
	}
	if !eligible {
		return d, ErrIneligible
	}
	d.Fingerprint = fingerprint(d)
	return d, nil
}

// ValidateInTransaction must run inside the transaction that durably creates a
// new placement authorization. Source mutation triggers and organization writes
// take the matching exclusive locks, retained until that authorization commits.
// The transaction must use READ COMMITTED so a lock wait cannot retain an
// earlier snapshot that predates a committed authority revocation.
// Callers must also require one decision per PRD vendor in their own line terms;
// this method cannot discover decisions removed from a caller's snapshot.
func (s *Service) ValidateInTransaction(ctx context.Context, tx pgx.Tx, scope Scope, decisions []Decision) error {
	if ctx == nil || tx == nil || !scopeOK(scope.TenantID, scope.Country) || !id(scope.CustomerID) || len(decisions) > 1000 {
		return ErrInvalid
	}
	if len(decisions) == 0 {
		return nil
	}
	var isolation string
	if e := tx.QueryRow(ctx, `SHOW transaction_isolation`).Scan(&isolation); e != nil {
		return e
	}
	if isolation != "read committed" {
		return ErrInvalid
	}
	if e := locks(ctx, tx, scope.TenantID, false); e != nil {
		return e
	}
	seen := map[string]string{}
	for _, d := range decisions {
		if !d.Enforced || d.PolicyVersion != Version || d.TenantID != scope.TenantID || d.Country != scope.Country || d.CustomerID != scope.CustomerID || !id(d.Vendor.VendorID) || !id(d.Delivery.AddressID) || d.Fingerprint == "" {
			return ErrConflict
		}
		// An unchanged fingerprint cannot authorize an edited duplicate snapshot.
		old := d
		old.Fingerprint = ""
		if fingerprint(old) != d.Fingerprint {
			return ErrConflict
		}
		key := d.Vendor.VendorID + ":" + d.Delivery.AddressID
		if old, ok := seen[key]; ok {
			if old != d.Fingerprint {
				return ErrConflict
			}
			continue
		}
		seen[key] = d.Fingerprint
		fresh, e := s.resolve(ctx, tx, scope, d.Vendor.VendorID, d.Delivery.AddressID, d.Vendor.Tier)
		if e != nil {
			return e
		}
		if fresh.Fingerprint != d.Fingerprint {
			return ErrConflict
		}
	}
	return nil
}

// Revalidate is useful for read previews. Placement uses ValidateInTransaction.
func (s *Service) Revalidate(ctx context.Context, scope Scope, d Decision) error {
	tx, e := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	if e = s.ValidateInTransaction(ctx, tx, scope, []Decision{d}); e != nil {
		return e
	}
	return tx.Commit(ctx)
}

func (s *Service) Workspace(ctx context.Context, tenant, country string) (Workspace, error) {
	w := Workspace{Country: country, VendorReach: []VendorReach{}, DeliveryLocations: []DeliveryLocation{}, Tiers: financial.VendorTiers(), SnapshotAt: s.clock().UTC()}
	if ctx == nil || !scopeOK(tenant, country) {
		return w, ErrForbidden
	}
	tx, e := s.pool.Begin(ctx)
	if e != nil {
		return w, e
	}
	defer tx.Rollback(ctx)
	if e = locks(ctx, tx, tenant, false); e != nil {
		return w, e
	}
	rows, e := tx.Query(ctx, `SELECT snapshot FROM configuration.vendor_geographic_reach WHERE tenant_id=$1 AND country=$2 ORDER BY vendor_id LIMIT 501`, tenant, country)
	if e != nil {
		return w, e
	}
	for rows.Next() {
		var raw []byte
		var v VendorReach
		if e = rows.Scan(&raw); e == nil {
			e = json.Unmarshal(raw, &v)
		}
		if e != nil {
			rows.Close()
			return w, e
		}
		w.VendorReach = append(w.VendorReach, v)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return w, e
	}
	if len(w.VendorReach) > 500 {
		w.HasMore = true
		w.VendorReach = w.VendorReach[:500]
	}
	rows, e = tx.Query(ctx, `SELECT snapshot FROM configuration.delivery_geographic_locations WHERE tenant_id=$1 AND country=$2 ORDER BY address_id LIMIT 501`, tenant, country)
	if e != nil {
		return w, e
	}
	for rows.Next() {
		var raw []byte
		var v DeliveryLocation
		if e = rows.Scan(&raw); e == nil {
			e = json.Unmarshal(raw, &v)
		}
		if e != nil {
			rows.Close()
			return w, e
		}
		w.DeliveryLocations = append(w.DeliveryLocations, v)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return w, e
	}
	if len(w.DeliveryLocations) > 500 {
		w.HasMore = true
		w.DeliveryLocations = w.DeliveryLocations[:500]
	}
	return w, tx.Commit(ctx)
}
