package localverticals

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/classifiedgeo"
	"github.com/yazhsab/planext4u-backend/internal/financial"
	"strings"
)

var ErrGeographyUnavailable = errors.New("registered classified geography is unavailable")

// EnableClassifiedGeography is installed by production composition after the
// paired registry/listing migrations. Legacy constructors remain schema-safe.
func (s *PostgresService) EnableClassifiedGeography()       { s.classifiedGeography.Store(true) }
func (s *PostgresService) EnableClassifiedVendorDiscovery() { s.classifiedVendorDiscovery.Store(true) }
func (s *PostgresService) ClassifiedGeographyReady(ctx context.Context) error {
	if !s.classifiedGeography.Load() {
		if s.classifiedVendorDiscovery.Load() {
			return ErrGeographyUnavailable
		}
		return nil
	}
	registry, _ := classifiedgeo.NewService(s.pool, s.clock)
	if err := registry.Ready(ctx); err != nil {
		return err
	}
	var ready bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM information_schema.columns WHERE table_schema='local_verticals' AND table_name='classified_listings' AND column_name='matrimony_profile')`).Scan(&ready)
	if err != nil {
		return err
	}
	if !ready {
		return ErrGeographyUnavailable
	}
	err = s.pool.QueryRow(ctx, `SELECT bool_and(COALESCE(has_table_privilege(to_regclass(name),'SELECT'),false)) AND COALESCE(has_function_privilege(to_regprocedure('identity.participant_is_operational(text,text,text)'),'EXECUTE'),false) FROM unnest(ARRAY['identity.geographic_subject_authority','supply.geographic_vendor_authority']) name`).Scan(&ready)
	if err != nil {
		return err
	}
	if !ready {
		return ErrGeographyUnavailable
	}
	if s.classifiedVendorDiscovery.Load() {
		err = s.pool.QueryRow(ctx, `SELECT bool_and(COALESCE(has_table_privilege(to_regclass(name),'SELECT'),false)) AND COALESCE(has_function_privilege(to_regprocedure('configuration.classified_distance_meters(bigint,bigint,bigint,bigint)'),'EXECUTE'),false) FROM unnest(ARRAY['commerce.geographic_address_authority','configuration.geography_nodes','configuration.geography_postal_codes','configuration.vendor_geographic_reach','configuration.delivery_geographic_locations']) name`).Scan(&ready)
		if err != nil {
			return err
		}
		if !ready {
			return ErrGeographyUnavailable
		}
		if err = s.classifiedBusinessReady(ctx); err != nil {
			return err
		}
	}
	return nil
}
func (s *PostgresService) ClassifiedGeographyOptions(ctx context.Context, actor Actor, kind, parent, cursor string, limit int) (classifiedgeo.OptionPage, error) {
	if !postgresLocalActor(actor) || !classifiedReader(actor) {
		return classifiedgeo.OptionPage{}, ErrForbidden
	}
	if !s.classifiedGeography.Load() {
		return classifiedgeo.OptionPage{}, ErrGeographyUnavailable
	}
	registry, _ := classifiedgeo.NewService(s.pool, s.clock)
	return registry.Options(ctx, actor.TenantID, actor.Country, kind, parent, cursor, limit)
}
func (s *PostgresService) prepareClassifiedRegistration(ctx context.Context, tx pgx.Tx, actor Actor, input ClassifiedRequest, value *ClassifiedListing) error {
	if !s.classifiedGeography.Load() {
		if s.classifiedVendorDiscovery.Load() {
			return ErrGeographyUnavailable
		}
		if input.CityID != "" || input.NeighborhoodID != "" || input.Job != nil || input.Matrimony != nil {
			return ErrGeographyUnavailable
		}
		return nil
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1,0))`, "organization:"+actor.TenantID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1,0))`, "commercialgeo:"+actor.TenantID); err != nil {
		return err
	}
	city, neighborhood := input.CityID, input.NeighborhoodID
	if city == "" {
		city, neighborhood = value.registeredCityID, value.registeredNeighborhoodID
	}
	if !localUUID(city) || (neighborhood != "" && !localUUID(neighborhood)) {
		return ErrInvalidRequest
	}
	location, err := classifiedgeo.Resolve(ctx, tx, actor.TenantID, actor.Country, city, neighborhood)
	if errors.Is(err, classifiedgeo.ErrUnavailable) || errors.Is(err, classifiedgeo.ErrInvalid) {
		return ErrInvalidRequest
	}
	if err != nil {
		return err
	}
	value.registeredCityID, value.registeredNeighborhoodID = city, neighborhood
	value.Location = &location
	value.GeographyStatus = "REGISTERED"
	value.Job = input.Job
	value.Matrimony = input.Matrimony
	cloned := cloneClassified(*value)
	value.Job = cloned.Job
	value.Matrimony = cloned.Matrimony
	return s.validateClassifiedPublisher(ctx, tx, actor, value)
}
func nullableClassifiedJSON(v any) any {
	switch value := v.(type) {
	case *ClassifiedJob:
		if value == nil {
			return nil
		}
	case *ClassifiedMatrimony:
		if value == nil {
			return nil
		}
	}
	raw, _ := json.Marshal(v)
	return raw
}
func (s *PostgresService) persistClassifiedRegistration(ctx context.Context, tx pgx.Tx, value ClassifiedListing) error {
	if !s.classifiedGeography.Load() {
		return nil
	}
	_, err := tx.Exec(ctx, `UPDATE local_verticals.classified_listings SET registered_city_id=NULLIF($2,'')::uuid,registered_neighborhood_id=NULLIF($3,'')::uuid,job_profile=$4,matrimony_profile=$5,publisher_kind=$8 WHERE id=$1 AND tenant_id=$6 AND country=$7`, value.ID, value.registeredCityID, value.registeredNeighborhoodID, nullableClassifiedJSON(value.Job), nullableClassifiedJSON(value.Matrimony), value.tenantID, value.country, value.PublisherKind)
	return err
}
func (s *PostgresService) currentClassifiedRegistration(ctx context.Context, q localQuerier, value ClassifiedListing) ClassifiedListing {
	if !s.classifiedGeography.Load() {
		value.PublisherKind = ""
		value.VendorTier = ""
		return value
	}
	if value.registeredCityID == "" {
		value.Location = nil
		value.GeographyStatus = "UNREGISTERED"
		return value
	}
	location, err := classifiedgeo.Resolve(ctx, q, value.tenantID, value.country, value.registeredCityID, value.registeredNeighborhoodID)
	if errors.Is(err, classifiedgeo.ErrUnavailable) && value.registeredNeighborhoodID != "" {
		location, err = classifiedgeo.Resolve(ctx, q, value.tenantID, value.country, value.registeredCityID, "")
	}
	if err != nil {
		value.Location = nil
		value.GeographyStatus = "UNAVAILABLE"
		return value
	}
	value.Location = &location
	value.GeographyStatus = "REGISTERED"
	return value
}
func validClassifiedSearch(v ClassifiedSearch) bool {
	if !profileText(strings.TrimSpace(v.Query), 0, 200) || !profileText(strings.TrimSpace(v.Locality), 0, 120) || !profileText(strings.TrimSpace(v.Category), 0, 64) || len(v.Cursor) > 1024 || len(v.GeographyKind) > 32 || len(v.GeographyID) > 128 {
		return false
	}
	if v.SalaryPeriod != "" && !map[string]bool{"MONTHLY": true, "ANNUAL": true, "HOURLY": true}[v.SalaryPeriod] || (v.MinSalaryMinor > 0 || v.MaxSalaryMinor > 0) && v.SalaryPeriod == "" {
		return false
	}
	if v.MinSalaryMinor > financial.MaxSafeMinor || v.MaxSalaryMinor > financial.MaxSafeMinor || v.MinimumAge > 100 {
		return false
	}
	if v.EmploymentType != "" && !map[string]bool{"FULL_TIME": true, "PART_TIME": true, "CONTRACT": true, "INTERNSHIP": true}[v.EmploymentType] || v.WorkMode != "" && !map[string]bool{"ONSITE": true, "HYBRID": true, "REMOTE": true}[v.WorkMode] || v.MinSalaryMinor < 0 || v.MaxSalaryMinor < 0 || v.MaxSalaryMinor > 0 && v.MinSalaryMinor > v.MaxSalaryMinor || v.MinimumAge < 0 || v.MaximumAge < 0 || v.MinimumAge > 0 && v.MinimumAge < 18 || v.MaximumAge > 100 || v.MaximumAge > 0 && v.MinimumAge > v.MaximumAge || v.Gender != "" && !map[string]bool{"FEMALE": true, "MALE": true, "NON_BINARY": true, "NOT_SPECIFIED": true}[v.Gender] {
		return false
	}
	if (v.EmploymentType != "" || v.WorkMode != "" || v.MinSalaryMinor > 0 || v.MaxSalaryMinor > 0 || v.SalaryPeriod != "") && strings.ToUpper(v.Category) != "JOBS" {
		return false
	}
	return (v.MinimumAge == 0 && v.MaximumAge == 0 && v.Gender == "") || strings.ToUpper(v.Category) == "MATRIMONY"
}
