package localverticals

import (
	"context"
	"errors"
)

func (s *PostgresService) classifiedBusinessReady(ctx context.Context) error {
	for _, query := range []string{
		`SELECT tenant_id,country,id,kind,parent_id,revision,zone_code FROM configuration.geography_nodes LIMIT 0`,
		`SELECT tenant_id,country,vendor_id,revision,city_id,active,valid_until,snapshot FROM configuration.vendor_geographic_reach LIMIT 0`,
		`SELECT tenant_id,country,address_id,customer_id,revision,city_id,active,valid_until,snapshot FROM configuration.delivery_geographic_locations LIMIT 0`,
		`SELECT tenant_id,country,id,customer_identity_id,revision,active,serviceable,label,line1,line2,postal_code,locality,latitude,longitude FROM commerce.geographic_address_authority LIMIT 0`,
		`SELECT tenant_id,country,identity_id,status,operational_allowed FROM identity.classified_business_authority LIMIT 0`,
	} {
		rows, err := s.pool.Query(ctx, query)
		if err != nil {
			return errors.Join(ErrGeographyUnavailable, err)
		}
		rows.Close()
		if err = rows.Err(); err != nil {
			return errors.Join(ErrGeographyUnavailable, err)
		}
	}
	var distance float64
	if err := s.pool.QueryRow(ctx, `SELECT configuration.classified_distance_meters(configuration.classified_coordinate('0'::jsonb),0,0,0)`).Scan(&distance); err != nil {
		return errors.Join(ErrGeographyUnavailable, err)
	}
	var active bool
	if err := s.pool.QueryRow(ctx, `SELECT identity.classified_subject_is_active('','IN','')`).Scan(&active); err != nil {
		return errors.Join(ErrGeographyUnavailable, err)
	}
	return nil
}
