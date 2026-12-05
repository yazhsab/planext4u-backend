package organization

import (
	"context"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const geographySelect = `SELECT g.id::text,COALESCE(g.parent_id::text,''),g.country,g.kind,g.level,g.code,g.name,g.zone_code,
 g.latitude_microdegrees,g.longitude_microdegrees,g.radius_meters,g.revision,g.updated_at,
 COALESCE((SELECT array_agg(p.postal_code ORDER BY p.postal_code) FROM configuration.geography_postal_codes p WHERE p.tenant_id=g.tenant_id AND p.country=g.country AND p.node_id=g.id),'{}'::text[])
 FROM configuration.geography_nodes g `

func scanGeography(row pgx.Row) (Geography, error) {
	var g Geography
	err := row.Scan(&g.ID, &g.ParentID, &g.Country, &g.Kind, &g.Level, &g.Code, &g.Name, &g.ZoneCode, &g.LatitudeMicrodegrees, &g.LongitudeMicrodegrees, &g.RadiusMeters, &g.Revision, &g.UpdatedAt, &g.PostalCodes)
	if err == pgx.ErrNoRows {
		return g, ErrNotFound
	}
	return g, err
}
func getGeography(ctx context.Context, q queryRow, tenant, country, id string) (Geography, error) {
	return scanGeography(q.QueryRow(ctx, geographySelect+`WHERE g.tenant_id=$1 AND (g.country=$2 OR g.kind='HQ') AND g.id=$3`, tenant, country, id))
}

func geographyLevel(kind string) int {
	return map[string]int{"HQ": 1, "COUNTRY": 2, "STATE": 3, "CITY": 4}[kind]
}
func coordinatesValid(lat, lng *int64, radius int64) bool {
	return (lat == nil) == (lng == nil) && radius >= 0 && radius <= 1000000 && (radius == 0 || lat != nil) && (lat == nil || *lat >= -90000000 && *lat <= 90000000 && *lng >= -180000000 && *lng <= 180000000)
}
func postalCodes(values []string) ([]string, bool) {
	if len(values) > 1000 {
		return nil, false
	}
	set := map[string]bool{}
	for _, raw := range values {
		v := strings.ToUpper(strings.ReplaceAll(strings.Join(strings.Fields(raw), ""), "-", ""))
		if !regexp.MustCompile(`^[A-Z0-9]{3,12}$`).MatchString(v) {
			return nil, false
		}
		set[v] = true
	}
	result := make([]string, 0, len(set))
	for v := range set {
		result = append(result, v)
	}
	sort.Strings(result)
	return result, true
}
func geographyEditable(kind, name, zone string, postal []string, lat, lng *int64, radius int64) bool {
	if !validName(name) || !coordinatesValid(lat, lng, radius) || (kind != "CITY" && len(postal) > 0) {
		return false
	}
	if kind != "STATE" {
		return zone == ""
	}
	return zone == "" || zone == "NORTH" || zone == "EAST" || zone == "WEST" || zone == "SOUTH"
}
func globalRequired(a Authorization, g Geography) bool {
	return (g.Kind == "HQ" || g.Kind == "COUNTRY") && !a.GlobalAuthority
}

func (s *Service) createGeography(ctx context.Context, tx pgx.Tx, a Authorization, target string, raw []byte, now time.Time) error {
	var v GeographyInput
	if !decode(raw, &v) || v.ID != target {
		return ErrInvalid
	}
	v.Kind = strings.ToUpper(v.Kind)
	v.Code = strings.ToUpper(strings.TrimSpace(v.Code))
	v.Name = strings.TrimSpace(v.Name)
	v.ZoneCode = strings.ToUpper(strings.TrimSpace(v.ZoneCode))
	level := geographyLevel(v.Kind)
	codes, ok := postalCodes(v.PostalCodes)
	if level == 0 || !ok || !geographyEditable(v.Kind, v.Name, v.ZoneCode, codes, v.LatitudeMicrodegrees, v.LongitudeMicrodegrees, v.RadiusMeters) {
		return ErrInvalid
	}
	country := a.Country
	if level <= 2 && !a.GlobalAuthority {
		return ErrForbidden
	}
	if level == 1 {
		country = ""
		if v.ParentID != "" || v.Code != "" && v.Code != "GLOBAL" {
			return ErrInvalid
		}
		v.Code = "GLOBAL"
	} else {
		if !validID(v.ParentID) {
			return ErrInvalid
		}
		parent, err := getGeography(ctx, tx, a.TenantID, a.Country, v.ParentID)
		if err != nil {
			return err
		}
		if parent.Level != level-1 || (level > 2 && parent.Country != country) {
			return ErrConflict
		}
		if level == 2 {
			if v.Code != "" && v.Code != country {
				return ErrForbidden
			}
			v.Code = country
		}
	}
	if !regexp.MustCompile(`^[A-Z0-9][A-Z0-9_-]{1,63}$`).MatchString(v.Code) {
		return ErrInvalid
	}
	_, err := tx.Exec(ctx, `INSERT INTO configuration.geography_nodes(id,tenant_id,country,parent_id,kind,level,code,name,zone_code,latitude_microdegrees,longitude_microdegrees,radius_meters,created_at,updated_at)
 VALUES($1,$2,$3,NULLIF($4,'')::uuid,$5,$6,$7,$8,$9,$10,$11,$12,$13,$13)`, target, a.TenantID, country, v.ParentID, v.Kind, level, v.Code, v.Name, v.ZoneCode, v.LatitudeMicrodegrees, v.LongitudeMicrodegrees, v.RadiusMeters, now)
	if err != nil {
		return err
	}
	return replacePostals(ctx, tx, a.TenantID, country, target, codes)
}

func replacePostals(ctx context.Context, tx pgx.Tx, tenant, country, id string, codes []string) error {
	if _, err := tx.Exec(ctx, `DELETE FROM configuration.geography_postal_codes WHERE tenant_id=$1 AND country=$2 AND node_id=$3`, tenant, country, id); err != nil {
		return err
	}
	if len(codes) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `INSERT INTO configuration.geography_postal_codes(tenant_id,country,node_id,postal_code) SELECT $1,$2,$3,unnest($4::text[])`, tenant, country, id, codes)
	return err
}

func (s *Service) updateGeography(ctx context.Context, tx pgx.Tx, a Authorization, target string, raw []byte, now time.Time) error {
	var v GeographyUpdate
	if !decode(raw, &v) || v.NodeID != target || v.ExpectedRevision < 1 {
		return ErrInvalid
	}
	old, err := getGeography(ctx, tx, a.TenantID, a.Country, target)
	if err != nil {
		return err
	}
	if globalRequired(a, old) {
		return ErrForbidden
	}
	if old.Revision != v.ExpectedRevision {
		return ErrConflict
	}
	v.Name = strings.TrimSpace(v.Name)
	v.ZoneCode = strings.ToUpper(strings.TrimSpace(v.ZoneCode))
	codes, ok := postalCodes(v.PostalCodes)
	if !ok || !geographyEditable(old.Kind, v.Name, v.ZoneCode, codes, v.LatitudeMicrodegrees, v.LongitudeMicrodegrees, v.RadiusMeters) {
		return ErrInvalid
	}
	if err = saveHistory(ctx, tx, a, "GEOGRAPHY", old.ID, old.Country, old.Revision, old, now); err != nil {
		return err
	}
	result, err := tx.Exec(ctx, `UPDATE configuration.geography_nodes SET name=$4,zone_code=$5,latitude_microdegrees=$6,longitude_microdegrees=$7,radius_meters=$8,revision=revision+1,updated_at=$9 WHERE tenant_id=$1 AND id=$2 AND revision=$3`, a.TenantID, target, v.ExpectedRevision, v.Name, v.ZoneCode, v.LatitudeMicrodegrees, v.LongitudeMicrodegrees, v.RadiusMeters, now)
	if err != nil {
		return err
	}
	if result.RowsAffected() != 1 {
		return ErrConflict
	}
	return replacePostals(ctx, tx, a.TenantID, old.Country, target, codes)
}

func (s *Service) reparentGeography(ctx context.Context, tx pgx.Tx, a Authorization, target string, raw []byte, now time.Time) error {
	var v ReparentInput
	if !decode(raw, &v) || v.NodeID != target || v.ExpectedRevision < 1 || !validID(v.ParentID) || target == v.ParentID {
		return ErrInvalid
	}
	old, err := getGeography(ctx, tx, a.TenantID, a.Country, target)
	if err != nil {
		return err
	}
	if globalRequired(a, old) {
		return ErrForbidden
	}
	if old.Level == 1 || old.Revision != v.ExpectedRevision || old.ParentID == v.ParentID {
		return ErrConflict
	}
	parent, err := getGeography(ctx, tx, a.TenantID, a.Country, v.ParentID)
	if err != nil {
		return err
	}
	if parent.Level != old.Level-1 || (old.Level > 2 && parent.Country != old.Country) {
		return ErrConflict
	}
	if err = saveHistory(ctx, tx, a, "GEOGRAPHY", old.ID, old.Country, old.Revision, old, now); err != nil {
		return err
	}
	result, err := tx.Exec(ctx, `UPDATE configuration.geography_nodes SET parent_id=$4,revision=revision+1,updated_at=$5 WHERE tenant_id=$1 AND id=$2 AND revision=$3`, a.TenantID, target, v.ExpectedRevision, v.ParentID, now)
	if err != nil {
		return err
	}
	if result.RowsAffected() != 1 {
		return ErrConflict
	}
	return nil
}
