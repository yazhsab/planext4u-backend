package commercialgeo

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/jackc/pgx/v5"
	"time"
)

// DiscoveryVendorInTransaction verifies the current independently approved
// business origin. It never accepts a caller tier or a replacement location.
func (s *Service) DiscoveryVendorInTransaction(ctx context.Context, tx pgx.Tx, tenant, country, vendor string) (VendorReach, error) {
	if ctx == nil || tx == nil || !scopeOK(tenant, country) || !id(vendor) {
		return VendorReach{}, ErrInvalid
	}
	if err := locks(ctx, tx, tenant, false); err != nil {
		return VendorReach{}, err
	}
	v, err := discoveryVendor(ctx, tx, tenant, country, vendor)
	if err != nil {
		return v, err
	}
	now, err := s.discoveryNow(ctx, tx)
	if err != nil {
		return VendorReach{}, err
	}
	if v.VendorID != vendor || !knownTier(v.Tier) || !v.Active || v.Revision < 1 || !now.Before(v.ValidUntil) || !validCoordinates(v.Coordinates) || !evidenceOK(v.EvidenceReference) {
		return VendorReach{}, ErrIncomplete
	}
	revision, err := s.vendorAuthority(ctx, tx, tenant, country, vendor)
	if err != nil {
		return VendorReach{}, err
	}
	if revision != v.ApplicationRevision {
		return VendorReach{}, ErrConflict
	}
	var online bool
	if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM identity.classified_business_authority WHERE tenant_id=$1 AND country=$2 AND identity_id=$3 AND status='ONLINE' AND operational_allowed)`, tenant, country, vendor).Scan(&online); err != nil {
		return VendorReach{}, err
	}
	if !online {
		return VendorReach{}, ErrIncomplete
	}
	path, err := path(ctx, tx, tenant, country, v.CityID)
	if err != nil {
		return VendorReach{}, err
	}
	states, err := assignedStates(ctx, tx, tenant, country, v.StateIDs)
	if err != nil {
		return VendorReach{}, err
	}
	if v.Tier == "PAN_INDIA_PLATINUM" {
		origin := false
		for _, state := range states {
			if state.ID == path[2].ID {
				origin = true
			}
		}
		if len(states) < 2 || !origin {
			return VendorReach{}, ErrIncomplete
		}
	} else if len(states) != 0 {
		return VendorReach{}, ErrIncomplete
	}
	if v.Tier == "PAN_INDIA_BRONZE" {
		if _, err = district(ctx, tx, tenant, country, v.CityID, path[2].ID); err != nil {
			return VendorReach{}, err
		}
	}
	if v.Tier == "PAN_INDIA_GOLD" && path[2].ZoneCode == "" {
		return VendorReach{}, ErrIncomplete
	}
	return v, nil
}

// ResolveDiscoveryInTransaction shares the audited distance and jurisdiction
// engine with purchase eligibility. The selected address belongs to this actual
// customer and must still match the independent hosted/geocoding authority.
func (s *Service) ResolveDiscoveryInTransaction(ctx context.Context, tx pgx.Tx, scope Scope, vendor, address string) (Decision, error) {
	if ctx == nil || tx == nil || !scopeOK(scope.TenantID, scope.Country) || !id(scope.CustomerID) || !id(vendor) || !id(address) {
		return Decision{}, ErrInvalid
	}
	if err := locks(ctx, tx, scope.TenantID, false); err != nil {
		return Decision{}, err
	}
	v, err := s.DiscoveryVendorInTransaction(ctx, tx, scope.TenantID, scope.Country, vendor)
	if err != nil {
		return Decision{}, err
	}
	if _, err = s.VerifyDiscoveryViewerInTransaction(ctx, tx, scope, address); err != nil {
		return Decision{}, err
	}
	decision, err := s.resolve(ctx, tx, scope, vendor, address, v.Tier)
	if err != nil {
		return decision, err
	}
	now, err := s.discoveryNow(ctx, tx)
	if err != nil {
		return Decision{}, err
	}
	if !now.Before(decision.Vendor.ValidUntil) || !now.Before(decision.Delivery.ValidUntil) {
		return Decision{}, ErrIncomplete
	}
	return decision, nil
}

type DiscoveryViewerLocation struct {
	AddressID            string `json:"address_id"`
	PostalCode           string `json:"-"`
	Label                string `json:"label"`
	Locality             string `json:"locality"`
	CityID               string `json:"city_id"`
	CityName             string `json:"city_name"`
	AuthorityFingerprint string `json:"-"`
}
type DiscoveryViewerPage struct {
	Items      []DiscoveryViewerLocation `json:"items"`
	NextCursor string                    `json:"next_cursor,omitempty"`
}

func (s *Service) VerifyDiscoveryViewerInTransaction(ctx context.Context, tx pgx.Tx, scope Scope, address string) (DiscoveryViewerLocation, error) {
	var result DiscoveryViewerLocation
	if ctx == nil || tx == nil || !scopeOK(scope.TenantID, scope.Country) || !id(scope.CustomerID) || !id(address) {
		return result, ErrInvalid
	}
	if err := locks(ctx, tx, scope.TenantID, false); err != nil {
		return result, err
	}
	if err := discoverySubjectActive(ctx, tx, scope); err != nil {
		return result, err
	}
	value, err := discoveryDelivery(ctx, tx, scope.TenantID, scope.Country, address)
	if err != nil {
		return result, err
	}
	now, err := s.discoveryNow(ctx, tx)
	if err != nil {
		return result, err
	}
	if value.AddressID != address || value.CustomerID != scope.CustomerID || value.Revision < 1 || !value.Active || !now.Before(value.ValidUntil) || !validCoordinates(value.Coordinates) || !evidenceOK(value.EvidenceReference) {
		return result, ErrIncomplete
	}
	revision, addressFingerprint, code, err := s.addressAuthority(ctx, tx, scope, address)
	if err != nil {
		return result, err
	}
	if revision != value.AddressRevision || addressFingerprint != value.AddressFingerprint {
		return result, ErrConflict
	}
	if err = postalCity(ctx, tx, scope.TenantID, scope.Country, code, value.CityID); err != nil {
		return result, err
	}
	ancestry, err := path(ctx, tx, scope.TenantID, scope.Country, value.CityID)
	if err != nil {
		return result, err
	}
	result.AddressID, result.CityID, result.PostalCode = address, value.CityID, code
	result.AuthorityFingerprint = fingerprint(struct {
		Delivery DeliveryLocation
		Path     []GeographyRevision
	}{value, ancestry})
	err = tx.QueryRow(ctx, `SELECT a.label,a.locality,c.name FROM commerce.geographic_address_authority a JOIN configuration.geography_nodes c ON c.tenant_id=a.tenant_id AND c.country=a.country AND c.id=$5 AND c.kind='CITY' WHERE a.tenant_id=$1 AND a.country=$2 AND a.customer_identity_id=$3 AND a.id=$4`, scope.TenantID, scope.Country, scope.CustomerID, address, value.CityID).Scan(&result.Label, &result.Locality, &result.CityName)
	return result, err
}

func (s *Service) discoveryNow(ctx context.Context, q query) (time.Time, error) {
	var now time.Time
	if err := q.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return time.Time{}, err
	}
	if configured := s.clock().UTC(); configured.After(now) {
		now = configured
	}
	return now.UTC(), nil
}

func discoverySubjectActive(ctx context.Context, q query, scope Scope) error {
	var allowed bool
	if err := q.QueryRow(ctx, `SELECT identity.classified_subject_is_active($1,$2,$3)`, scope.TenantID, scope.Country, scope.CustomerID).Scan(&allowed); err != nil {
		return err
	}
	if !allowed {
		return ErrIncomplete
	}
	return nil
}

// Read current physical head metadata as well as the immutable JSON proof. A
// mismatched head never turns stale evidence into a discovery authorization.
func discoveryVendor(ctx context.Context, q query, tenant, country, vendor string) (VendorReach, error) {
	var v VendorReach
	var raw []byte
	var revision int64
	var city string
	var active bool
	var until time.Time
	err := q.QueryRow(ctx, `SELECT revision,city_id::text,active,valid_until,snapshot FROM configuration.vendor_geographic_reach WHERE tenant_id=$1 AND country=$2 AND vendor_id=$3`, tenant, country, vendor).Scan(&revision, &city, &active, &until, &raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return v, ErrIncomplete
	}
	if err != nil {
		return v, err
	}
	if json.Unmarshal(raw, &v) != nil || v.VendorID != vendor || v.Revision != revision || v.CityID != city || v.Active != active || !v.ValidUntil.Truncate(time.Microsecond).Equal(until) {
		return VendorReach{}, ErrIncomplete
	}
	return v, nil
}
func discoveryDelivery(ctx context.Context, q query, tenant, country, address string) (DeliveryLocation, error) {
	var v DeliveryLocation
	var raw []byte
	var revision int64
	var customer, city string
	var active bool
	var until time.Time
	err := q.QueryRow(ctx, `SELECT revision,customer_id::text,city_id::text,active,valid_until,snapshot FROM configuration.delivery_geographic_locations WHERE tenant_id=$1 AND country=$2 AND address_id=$3`, tenant, country, address).Scan(&revision, &customer, &city, &active, &until, &raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return v, ErrIncomplete
	}
	if err != nil {
		return v, err
	}
	if json.Unmarshal(raw, &v) != nil || v.AddressID != address || v.CustomerID != customer || v.Revision != revision || v.CityID != city || v.Active != active || !v.ValidUntil.Truncate(time.Microsecond).Equal(until) {
		return DeliveryLocation{}, ErrIncomplete
	}
	return v, nil
}
func (s *Service) DiscoveryViewerLocations(ctx context.Context, scope Scope, cursor string, limit int) (DiscoveryViewerPage, error) {
	result := DiscoveryViewerPage{Items: []DiscoveryViewerLocation{}}
	if ctx == nil || !scopeOK(scope.TenantID, scope.Country) || !id(scope.CustomerID) || (cursor != "" && !id(cursor)) || limit < 1 || limit > 100 {
		return result, ErrInvalid
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadOnly})
	if err != nil {
		return result, err
	}
	defer tx.Rollback(ctx)
	if err = locks(ctx, tx, scope.TenantID, false); err != nil {
		return result, err
	}
	if err = s.active(ctx, tx, scope.TenantID, scope.Country, scope.CustomerID, "CUSTOMER"); err != nil {
		return result, err
	}
	if err = discoverySubjectActive(ctx, tx, scope); err != nil {
		return result, err
	}
	rows, err := tx.Query(ctx, `SELECT address_id::text FROM configuration.delivery_geographic_locations WHERE tenant_id=$1 AND country=$2 AND customer_id=$3 AND active AND valid_until>$4 AND($5='' OR address_id>NULLIF($5,'')::uuid) ORDER BY address_id LIMIT $6`, scope.TenantID, scope.Country, scope.CustomerID, s.clock().UTC(), cursor, limit+1)
	if err != nil {
		return result, err
	}
	ids := []string{}
	for rows.Next() {
		var address string
		if err = rows.Scan(&address); err != nil {
			rows.Close()
			return result, err
		}
		ids = append(ids, address)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return result, err
	}
	if len(ids) > limit {
		ids = ids[:limit]
		result.NextCursor = ids[limit-1]
	}
	for _, address := range ids {
		location, err := s.VerifyDiscoveryViewerInTransaction(ctx, tx, scope, address)
		if errors.Is(err, ErrInvalid) || errors.Is(err, ErrIncomplete) || errors.Is(err, ErrConflict) {
			continue
		}
		if err != nil {
			return result, err
		}
		result.Items = append(result.Items, location)
	}
	return result, tx.Commit(ctx)
}
