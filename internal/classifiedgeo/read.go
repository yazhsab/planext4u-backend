package classifiedgeo

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5"
	"strings"
)

type Query interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func (s *Service) Location(ctx context.Context, tenant, country, city string) (Location, error) {
	return ResolveCityInTransaction(ctx, s.pool, tenant, country, city)
}

// ResolveCityInTransaction preserves current explicit district revision proof
// for consumers such as commercial reach. Callers serialize with organization
// and commercialgeo scope locks when using the result as mutation authority.
func ResolveCityInTransaction(ctx context.Context, q Query, tenant, country, city string) (Location, error) {
	var v Location
	if ctx == nil || q == nil || !scope(tenant, country) || !id(city) {
		return v, ErrInvalid
	}
	err := q.QueryRow(ctx, `SELECT city_id::text,city_name,city_revision,state_id::text,state_name,state_revision,country_id::text,country_name,zone_code,COALESCE(district_id::text,''),COALESCE(district_name,''),COALESCE(district_revision,0),COALESCE(assignment_revision,0) FROM configuration.classified_city_geography WHERE tenant_id=$1 AND country=$2 AND city_id=$3`, tenant, country, city).Scan(&v.CityID, &v.CityName, &v.CityRevision, &v.StateID, &v.StateName, &v.StateRevision, &v.CountryID, &v.CountryName, &v.ZoneCode, &v.DistrictID, &v.DistrictName, &v.DistrictRevision, &v.AssignmentRevision)
	if errors.Is(err, pgx.ErrNoRows) {
		return v, ErrUnavailable
	}
	v.DistrictActive = v.DistrictID != ""
	return v, err
}
func Resolve(ctx context.Context, q Query, tenant, country, city, neighborhood string) (Location, error) {
	v, err := ResolveCityInTransaction(ctx, q, tenant, country, city)
	if err != nil || neighborhood == "" {
		return v, err
	}
	if !id(neighborhood) {
		return v, ErrInvalid
	}
	err = q.QueryRow(ctx, `SELECT id::text,name,revision FROM configuration.geography_areas WHERE tenant_id=$1 AND country=$2 AND id=$3 AND kind='NEIGHBORHOOD' AND parent_geography_id=$4 AND active`, tenant, country, neighborhood, city).Scan(&v.NeighborhoodID, &v.NeighborhoodName, &v.NeighborhoodRevision)
	if errors.Is(err, pgx.ErrNoRows) {
		return v, ErrUnavailable
	}
	return v, err
}
func (s *Service) Options(ctx context.Context, tenant, country, kind, parent, cursor string, limit int) (OptionPage, error) {
	page := OptionPage{Items: []Option{}}
	if !scope(tenant, country) || !map[string]bool{"NATIONAL": true, "ZONE": true, "STATE": true, "DISTRICT": true, "CITY": true, "NEIGHBORHOOD": true}[kind] || (parent != "" && !id(parent)) || len(cursor) > 80 || strings.TrimSpace(cursor) != cursor || limit < 1 || limit > 500 {
		return page, ErrInvalid
	}
	rows, err := s.pool.Query(ctx, `SELECT id,kind,name,parent_id,zone_code,revision FROM configuration.classified_geography_options WHERE tenant_id=$1 AND country=$2 AND kind=$3 AND($4='' OR parent_id=$4) AND id>$5 ORDER BY id LIMIT $6`, tenant, country, kind, parent, cursor, limit+1)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	for rows.Next() {
		var v Option
		if err = rows.Scan(&v.ID, &v.Kind, &v.Name, &v.ParentID, &v.ZoneCode, &v.Revision); err != nil {
			return page, err
		}
		page.Items = append(page.Items, v)
	}
	if err = rows.Err(); err != nil {
		return page, err
	}
	if len(page.Items) > limit {
		page.Items = page.Items[:limit]
		page.NextCursor = page.Items[limit-1].ID
	}
	return page, nil
}
func (s *Service) Areas(ctx context.Context, tenant, country, cursor string, limit int) (AreaPage, error) {
	page := AreaPage{Items: []Area{}}
	if !scope(tenant, country) || (cursor != "" && !id(cursor)) || limit < 1 || limit > 500 {
		return page, ErrInvalid
	}
	rows, err := s.pool.Query(ctx, `SELECT id::text,kind,parent_geography_id::text,code,name,active,revision,updated_at FROM configuration.geography_areas WHERE tenant_id=$1 AND country=$2 AND($3='' OR id>NULLIF($3,'')::uuid) ORDER BY id LIMIT $4`, tenant, country, cursor, limit+1)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	for rows.Next() {
		var v Area
		if err = rows.Scan(&v.ID, &v.Kind, &v.ParentID, &v.Code, &v.Name, &v.Active, &v.Revision, &v.UpdatedAt); err != nil {
			return page, err
		}
		page.Items = append(page.Items, v)
	}
	if err = rows.Err(); err != nil {
		return page, err
	}
	if len(page.Items) > limit {
		page.Items = page.Items[:limit]
		page.NextCursor = page.Items[limit-1].ID
	}
	return page, nil
}
