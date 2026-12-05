package localverticals

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/commercialgeo"
)

func classifiedPublisher(actor Actor) bool {
	return validActor(actor) && (hasRole(actor, "CUSTOMER") || hasRole(actor, "VENDOR") || hasRole(actor, "RESTAURANT_VENDOR"))
}
func classifiedReader(actor Actor) bool { return browserReader(actor) || classifiedPublisher(actor) }
func classifiedTxOptions(enabled bool) pgx.TxOptions {
	if enabled {
		return pgx.TxOptions{IsoLevel: pgx.ReadCommitted}
	}
	return pgx.TxOptions{IsoLevel: pgx.Serializable}
}
func classifiedPublisherAuthority(ctx context.Context, q localQuerier, tenant, country, subject, prior string) (string, error) {
	var business, eligible bool
	err := q.QueryRow(ctx, `SELECT $4='VENDOR' OR EXISTS(SELECT 1 FROM supply.geographic_vendor_authority a WHERE a.tenant_id=$1::uuid AND a.country=$2 AND a.vendor_identity_id=$3::uuid) OR EXISTS(SELECT 1 FROM identity.geographic_subject_authority i WHERE i.tenant_id=$1::text AND i.id=$3::text AND i.is_vendor),EXISTS(SELECT 1 FROM identity.geographic_subject_authority i WHERE i.tenant_id=$1::text AND i.id=$3::text AND i.disabled_at IS NULL AND(i.is_customer OR i.is_vendor)) AND identity.participant_is_operational($1::text,$2::text,$3::text)`, tenant, country, subject, prior).Scan(&business, &eligible)
	if err != nil {
		return "", err
	}
	if !eligible {
		return "", ErrForbidden
	}
	if business {
		return "VENDOR", nil
	}
	return "USER", nil
}
func (s *PostgresService) validateClassifiedPublisher(ctx context.Context, tx pgx.Tx, actor Actor, value *ClassifiedListing) error {
	kind, err := classifiedPublisherAuthority(ctx, tx, actor.TenantID, actor.Country, actor.Subject, value.PublisherKind)
	if err != nil {
		return err
	}
	value.PublisherKind = kind
	if s.classifiedVendorDiscovery.Load() {
		if err = classifiedSubjectCurrent(ctx, tx, actor.TenantID, actor.Country, actor.Subject); err != nil {
			return err
		}
	}
	if kind != "VENDOR" {
		return nil
	}
	if !s.classifiedVendorDiscovery.Load() {
		return ErrGeographyUnavailable
	}
	geo, _ := commercialgeo.NewService(s.pool, s.clock)
	origin, err := geo.DiscoveryVendorInTransaction(ctx, tx, actor.TenantID, actor.Country, actor.Subject)
	if errors.Is(err, commercialgeo.ErrInvalid) || errors.Is(err, commercialgeo.ErrIncomplete) || errors.Is(err, commercialgeo.ErrConflict) || errors.Is(err, commercialgeo.ErrIneligible) {
		return ErrGeographyUnavailable
	}
	if err != nil {
		return err
	}
	if origin.CityID != value.registeredCityID {
		return ErrInvalidRequest
	}
	value.VendorTier = origin.Tier
	return nil
}
func (s *PostgresService) ClassifiedViewerLocations(ctx context.Context, actor Actor, cursor string, limit int) (commercialgeo.DiscoveryViewerPage, error) {
	if !postgresLocalActor(actor) || !customer(actor) {
		return commercialgeo.DiscoveryViewerPage{}, ErrForbidden
	}
	if !s.classifiedGeography.Load() || !s.classifiedVendorDiscovery.Load() {
		return commercialgeo.DiscoveryViewerPage{}, ErrGeographyUnavailable
	}
	geo, _ := commercialgeo.NewService(s.pool, s.clock)
	position := ""
	if cursor != "" {
		var value classifiedViewerCursor
		if err := s.openClassifiedCursor(cursor, classifiedViewerCursorScope(actor), &value); err != nil || !localUUID(value.ID) {
			return commercialgeo.DiscoveryViewerPage{}, ErrInvalidRequest
		}
		position = value.ID
	}
	page, err := geo.DiscoveryViewerLocations(ctx, commercialgeo.Scope{TenantID: actor.TenantID, Country: actor.Country, CustomerID: actor.Subject}, position, limit)
	if err != nil {
		return page, err
	}
	if page.NextCursor != "" {
		page.NextCursor, err = s.sealClassifiedCursor(classifiedViewerCursor{ID: page.NextCursor}, classifiedViewerCursorScope(actor))
	}
	return page, err
}

// This conservative SQL screen only reduces candidate work. Exact current
// authority and the unrounded radius are always checked by commercialgeo before
// returning a business listing; the extra metre avoids boundary false negatives
// from differing database/Go floating-point implementations.
const classifiedBusiness = `(publisher_kind='VENDOR' OR EXISTS(SELECT 1 FROM supply.geographic_vendor_authority publisher WHERE publisher.tenant_id=classified_listings.tenant_id AND publisher.country=classified_listings.country AND publisher.vendor_identity_id=classified_listings.owner_identity_id) OR EXISTS(SELECT 1 FROM identity.geographic_subject_authority publisher WHERE publisher.tenant_id=classified_listings.tenant_id::text AND publisher.id=classified_listings.owner_identity_id::text AND publisher.is_vendor))`
const classifiedVendorCandidates = `EXISTS(
 SELECT 1 FROM configuration.vendor_geographic_reach v
 JOIN identity.classified_business_authority online ON online.tenant_id=v.tenant_id::text AND online.country=v.country AND online.identity_id=v.vendor_id::text AND online.status='ONLINE' AND online.operational_allowed
 JOIN configuration.delivery_geographic_locations d ON d.tenant_id=v.tenant_id AND d.country=v.country AND d.address_id=NULLIF($22,'')::uuid AND d.customer_id=$23::uuid AND d.active AND d.valid_until>$6
 JOIN configuration.classified_city_geography vg ON vg.tenant_id=v.tenant_id AND vg.country=v.country AND vg.city_id=v.city_id
 JOIN configuration.classified_city_geography ag ON ag.tenant_id=d.tenant_id AND ag.country=d.country AND ag.city_id=d.city_id
 JOIN supply.geographic_vendor_authority source ON source.tenant_id=v.tenant_id AND source.country=v.country AND source.vendor_identity_id=v.vendor_id AND source.status='APPROVED' AND source.verified AND source.revision::text=v.snapshot->>'application_revision'
 WHERE v.tenant_id=classified_listings.tenant_id AND v.country=classified_listings.country AND v.vendor_id=classified_listings.owner_identity_id AND v.city_id=classified_listings.registered_city_id AND v.active AND v.valid_until>$6
 AND CASE v.snapshot->>'tier'
 WHEN 'LOCAL_BASIC' THEN configuration.classified_distance_meters(configuration.classified_coordinate(v.snapshot->'coordinates'->'latitude_microdegrees'),configuration.classified_coordinate(v.snapshot->'coordinates'->'longitude_microdegrees'),configuration.classified_coordinate(d.snapshot->'coordinates'->'latitude_microdegrees'),configuration.classified_coordinate(d.snapshot->'coordinates'->'longitude_microdegrees'))<=2001
 WHEN 'LOCAL_STANDARD' THEN configuration.classified_distance_meters(configuration.classified_coordinate(v.snapshot->'coordinates'->'latitude_microdegrees'),configuration.classified_coordinate(v.snapshot->'coordinates'->'longitude_microdegrees'),configuration.classified_coordinate(d.snapshot->'coordinates'->'latitude_microdegrees'),configuration.classified_coordinate(d.snapshot->'coordinates'->'longitude_microdegrees'))<=5001
 WHEN 'LOCAL_PREMIUM' THEN configuration.classified_distance_meters(configuration.classified_coordinate(v.snapshot->'coordinates'->'latitude_microdegrees'),configuration.classified_coordinate(v.snapshot->'coordinates'->'longitude_microdegrees'),configuration.classified_coordinate(d.snapshot->'coordinates'->'latitude_microdegrees'),configuration.classified_coordinate(d.snapshot->'coordinates'->'longitude_microdegrees'))<=10001
 WHEN 'PAN_INDIA_BRONZE' THEN vg.district_id IS NOT NULL AND vg.district_id=ag.district_id
 WHEN 'PAN_INDIA_SILVER' THEN vg.state_id=ag.state_id
 WHEN 'PAN_INDIA_GOLD' THEN vg.zone_code<>'' AND vg.zone_code=ag.zone_code
 WHEN 'PAN_INDIA_PLATINUM' THEN CASE WHEN jsonb_typeof(v.snapshot->'state_ids')='array' THEN jsonb_array_length(v.snapshot->'state_ids')>=2 AND(v.snapshot->'state_ids')@>jsonb_build_array(vg.state_id::text) AND(v.snapshot->'state_ids')@>jsonb_build_array(ag.state_id::text) ELSE false END
 WHEN 'PAN_INDIA_DIAMOND' THEN vg.country_id=ag.country_id ELSE false END)`
