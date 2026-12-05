package commercialgeo

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/financial"
	"github.com/yazhsab/planext4u-backend/internal/participantguard"
)

type Service struct {
	newActivity bool
	pool        *pgxpool.Pool
	clock       func() time.Time
}

func NewService(pool *pgxpool.Pool, clock func() time.Time) (*Service, error) {
	if pool == nil || clock == nil {
		return nil, ErrInvalid
	}
	return &Service{pool: pool, clock: clock}, nil
}
func (s *Service) Ready(ctx context.Context) error {
	var ready bool
	err := s.pool.QueryRow(ctx, `SELECT to_regclass('configuration.commercial_geo_commands') IS NOT NULL
 AND to_regclass('configuration.vendor_geographic_reach') IS NOT NULL AND to_regclass('configuration.delivery_geographic_locations') IS NOT NULL
 AND to_regclass('commerce.geographic_address_authority') IS NOT NULL AND to_regclass('supply.geographic_vendor_authority') IS NOT NULL
 AND to_regclass('identity.geographic_subject_authority') IS NOT NULL AND to_regprocedure('identity.participant_is_operational(text,text,text)') IS NOT NULL`).Scan(&ready)
	if err != nil {
		return err
	}
	if !ready {
		return ErrIncomplete
	}
	if s.newActivity {
		return participantguard.NewActivityReady(ctx, s.pool)
	}
	return nil
}

type query interface {
	QueryRow(context.Context, string, ...any) pgx.Row
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

func id(v string) bool         { u, e := uuid.Parse(v); return e == nil && u != uuid.Nil && u.String() == v }
func scopeOK(t, c string) bool { return id(t) && regexp.MustCompile(`^[A-Z]{2}$`).MatchString(c) }
func validCoordinates(c Coordinates) bool {
	return c.Latitude >= -90000000 && c.Latitude <= 90000000 && c.Longitude >= -180000000 && c.Longitude <= 180000000
}
func coordinatesPresent(raw []byte) bool {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return false
	}
	var c map[string]json.RawMessage
	if json.Unmarshal(fields["coordinates"], &c) != nil || len(c) != 2 {
		return false
	}
	for _, key := range []string{"latitude_microdegrees", "longitude_microdegrees"} {
		v, ok := c[key]
		if !ok || string(v) == "null" {
			return false
		}
	}
	return true
}
func evidenceOK(v string) bool { return regexp.MustCompile(`^[A-Za-z0-9._:/-]{8,512}$`).MatchString(v) }
func decode(raw []byte, v any) bool {
	if len(raw) > 65536 {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	return d.Decode(v) == nil && d.Decode(new(any)) == io.EOF
}
func fingerprint(v any) string {
	b, _ := json.Marshal(v)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}
func postal(v string) string {
	return strings.ToUpper(strings.NewReplacer(" ", "", "-", "").Replace(v))
}
func dbError(err error) error {
	var p *pgconn.PgError
	if errors.As(err, &p) {
		switch p.Code {
		case "23505", "23503":
			return ErrConflict
		case "23514", "22003", "22001":
			return ErrInvalid
		}
	}
	return err
}
func locks(ctx context.Context, tx pgx.Tx, tenant string, write bool) error {
	if _, e := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1,0))`, "organization:"+tenant); e != nil {
		return e
	}
	f := `SELECT pg_advisory_xact_lock_shared(hashtextextended($1,0))`
	if write {
		f = `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`
	}
	_, e := tx.Exec(ctx, f, "commercialgeo:"+tenant)
	return e
}

func (s *Service) Apply(ctx context.Context, a Authorization, action, target string, raw []byte) error {
	a.Reason = strings.TrimSpace(a.Reason)
	if ctx == nil || !scopeOK(a.TenantID, a.Country) || !id(a.RequestedBy) || !id(a.ApprovedBy) || a.RequestedBy == a.ApprovedBy || utf8.RuneCountInString(a.Reason) < 8 || utf8.RuneCountInString(a.Reason) > 500 || !regexp.MustCompile(`^[A-Za-z0-9._:-]{8,160}$`).MatchString(a.ChangeID) {
		return ErrForbidden
	}
	if !id(target) || len(raw) > 65536 || !json.Valid(raw) {
		return ErrInvalid
	}
	fp := fingerprint(struct {
		Auth           Authorization
		Action, Target string
		Payload        json.RawMessage
	}{a, action, target, raw})
	tx, e := s.pool.Begin(ctx)
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	if e = locks(ctx, tx, a.TenantID, true); e != nil {
		return e
	}
	var old string
	e = tx.QueryRow(ctx, `SELECT fingerprint FROM configuration.commercial_geo_commands WHERE change_id=$1`, a.ChangeID).Scan(&old)
	if e == nil {
		if old != fp {
			return ErrConflict
		}
		return nil
	}
	if e != pgx.ErrNoRows {
		return e
	}
	now := s.clock().UTC()
	switch action {
	case SetVendorReach:
		e = s.setVendor(ctx, tx, a, target, raw, now)
	case AttestDeliveryLocation:
		e = s.setDelivery(ctx, tx, a, target, raw, now)
	case RevokeVendorReach, RevokeDeliveryLocation:
		e = s.revoke(ctx, tx, a, action, target, raw, now)
	default:
		return ErrInvalid
	}
	if e != nil {
		return dbError(e)
	}
	_, e = tx.Exec(ctx, `INSERT INTO configuration.commercial_geo_commands(change_id,tenant_id,country,fingerprint,requested_by,approved_by,action,target_id,reason,payload,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`, a.ChangeID, a.TenantID, a.Country, fp, a.RequestedBy, a.ApprovedBy, action, target, a.Reason, raw, now)
	if e != nil {
		return dbError(e)
	}
	return dbError(tx.Commit(ctx))
}

func (s *Service) active(ctx context.Context, q query, tenant, country, subject, role string) error {
	var ok bool
	e := q.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM identity.geographic_subject_authority WHERE tenant_id=$1 AND id=$2 AND disabled_at IS NULL AND CASE $3 WHEN 'VENDOR' THEN is_vendor WHEN 'CUSTOMER' THEN is_customer ELSE false END) AND identity.participant_is_operational($1,$4,$2)`, tenant, subject, role, country).Scan(&ok)
	if e != nil {
		return e
	}
	if !ok {
		return ErrIncomplete
	}
	if s.newActivity {
		if e = participantguard.CheckNewActivity(ctx, q, tenant, country, subject); e != nil {
			if errors.Is(e, participantguard.ErrDenied) {
				return ErrIncomplete
			}
			return e
		}
	}
	return nil
}
func (s *Service) vendorAuthority(ctx context.Context, q query, t, c, v string) (int64, error) {
	var revision int64
	e := q.QueryRow(ctx, `SELECT revision FROM supply.geographic_vendor_authority WHERE tenant_id=$1 AND country=$2 AND vendor_identity_id=$3 AND status='APPROVED' AND verified`, t, c, v).Scan(&revision)
	if e == pgx.ErrNoRows {
		return 0, ErrIncomplete
	}
	if e != nil {
		return 0, e
	}
	if e = s.active(ctx, q, t, c, v, "VENDOR"); e != nil {
		return 0, e
	}
	return revision, nil
}
func (s *Service) addressAuthority(ctx context.Context, q query, scope Scope, address string) (int64, string, string, error) {
	var revision int64
	var code string
	var content []byte
	e := q.QueryRow(ctx, `SELECT revision,postal_code,jsonb_build_array(id,tenant_id,country,customer_identity_id,revision,active,serviceable,label,line1,line2,postal_code,locality,latitude,longitude) FROM commerce.geographic_address_authority WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3 AND id=$4 AND active AND serviceable`, scope.TenantID, scope.Country, scope.CustomerID, address).Scan(&revision, &code, &content)
	if e == pgx.ErrNoRows {
		return 0, "", "", ErrIncomplete
	}
	if e != nil {
		return 0, "", "", e
	}
	if e = s.active(ctx, q, scope.TenantID, scope.Country, scope.CustomerID, "CUSTOMER"); e != nil {
		return 0, "", "", e
	}
	h := sha256.Sum256(content)
	return revision, hex.EncodeToString(h[:]), postal(code), nil
}
func path(ctx context.Context, q query, t, c, city string) ([]GeographyRevision, error) {
	rows, e := q.Query(ctx, `WITH RECURSIVE p AS(SELECT id,parent_id,kind,level,revision,zone_code FROM configuration.geography_nodes WHERE tenant_id=$1 AND country=$2 AND id=$3 AND kind='CITY' UNION ALL SELECT g.id,g.parent_id,g.kind,g.level,g.revision,g.zone_code FROM configuration.geography_nodes g JOIN p ON g.id=p.parent_id WHERE g.tenant_id=$1 AND (g.country=$2 OR g.kind='HQ')) SELECT id::text,kind,revision,zone_code FROM p ORDER BY level`, t, c, city)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []GeographyRevision{}
	for rows.Next() {
		var g GeographyRevision
		if e = rows.Scan(&g.ID, &g.Kind, &g.Revision, &g.ZoneCode); e != nil {
			return nil, e
		}
		out = append(out, g)
	}
	if e = rows.Err(); e != nil {
		return nil, e
	}
	if len(out) != 4 || out[0].Kind != "HQ" || out[1].Kind != "COUNTRY" || out[2].Kind != "STATE" || out[3].Kind != "CITY" {
		return nil, ErrIncomplete
	}
	return out, nil
}
func assignedStates(ctx context.Context, q query, t, c string, ids []string) ([]GeographyRevision, error) {
	if len(ids) > 100 {
		return nil, ErrInvalid
	}
	out := []GeographyRevision{}
	seen := map[string]bool{}
	for _, v := range ids {
		if !id(v) || seen[v] {
			return nil, ErrInvalid
		}
		seen[v] = true
		var g GeographyRevision
		e := q.QueryRow(ctx, `SELECT id::text,kind,revision,zone_code FROM configuration.geography_nodes WHERE tenant_id=$1 AND country=$2 AND id=$3 AND kind='STATE'`, t, c, v).Scan(&g.ID, &g.Kind, &g.Revision, &g.ZoneCode)
		if e == pgx.ErrNoRows {
			return nil, ErrIncomplete
		}
		if e != nil {
			return nil, e
		}
		out = append(out, g)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}
func postalCity(ctx context.Context, q query, t, c, code, city string) error {
	var ok bool
	e := q.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM configuration.geography_postal_codes WHERE tenant_id=$1 AND country=$2 AND postal_code=$3 AND node_id=$4)`, t, c, code, city).Scan(&ok)
	if e != nil {
		return e
	}
	if !ok {
		return ErrIncomplete
	}
	return nil
}
func getVendor(ctx context.Context, q query, t, c, v string) (VendorReach, error) {
	var raw []byte
	e := q.QueryRow(ctx, `SELECT snapshot FROM configuration.vendor_geographic_reach WHERE tenant_id=$1 AND country=$2 AND vendor_id=$3`, t, c, v).Scan(&raw)
	if e == pgx.ErrNoRows {
		return VendorReach{}, ErrIncomplete
	}
	var out VendorReach
	if e == nil {
		e = json.Unmarshal(raw, &out)
	}
	return out, e
}
func getDelivery(ctx context.Context, q query, t, c, a string) (DeliveryLocation, error) {
	var raw []byte
	e := q.QueryRow(ctx, `SELECT snapshot FROM configuration.delivery_geographic_locations WHERE tenant_id=$1 AND country=$2 AND address_id=$3`, t, c, a).Scan(&raw)
	if e == pgx.ErrNoRows {
		return DeliveryLocation{}, ErrIncomplete
	}
	var out DeliveryLocation
	if e == nil {
		e = json.Unmarshal(raw, &out)
	}
	return out, e
}
func history(ctx context.Context, tx pgx.Tx, a Authorization, kind, target string, revision int64, v any, now time.Time) error {
	b, _ := json.Marshal(v)
	_, e := tx.Exec(ctx, `INSERT INTO configuration.commercial_geo_history(tenant_id,country,entity_kind,entity_id,revision,snapshot,superseded_at,change_id) VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, a.TenantID, a.Country, kind, target, revision, b, now, a.ChangeID)
	return e
}
func validUntil(v, now time.Time) bool { return v.After(now) && !v.After(now.Add(366*24*time.Hour)) }
func knownTier(v string) bool {
	for _, t := range financial.VendorTiers() {
		if t.Name == v {
			return true
		}
	}
	return false
}
func (s *Service) setVendor(ctx context.Context, tx pgx.Tx, a Authorization, target string, raw []byte, now time.Time) error {
	var in VendorReachInput
	if !decode(raw, &in) || !coordinatesPresent(raw) || in.ExpectedRevision < 0 || in.ApplicationRevision < 1 || !knownTier(in.Tier) || !id(in.CityID) || !validCoordinates(in.Coordinates) || !evidenceOK(in.EvidenceReference) || !validUntil(in.ValidUntil, now) {
		return ErrInvalid
	}
	r, e := s.vendorAuthority(ctx, tx, a.TenantID, a.Country, target)
	if e != nil {
		return e
	}
	if r != in.ApplicationRevision {
		return ErrConflict
	}
	p, e := path(ctx, tx, a.TenantID, a.Country, in.CityID)
	if e != nil {
		return e
	}
	states, e := assignedStates(ctx, tx, a.TenantID, a.Country, in.StateIDs)
	if e != nil {
		return e
	}
	if in.Tier == "PAN_INDIA_PLATINUM" {
		if len(states) < 2 {
			return ErrInvalid
		}
		hasOrigin := false
		for _, g := range states {
			if g.ID == p[2].ID {
				hasOrigin = true
			}
		}
		if !hasOrigin {
			return ErrInvalid
		}
	} else if len(states) != 0 {
		return ErrInvalid
	}
	if in.Tier == "PAN_INDIA_GOLD" && p[2].ZoneCode == "" {
		return ErrIncomplete
	}
	if in.Tier == "PAN_INDIA_BRONZE" {
		if _, e = district(ctx, tx, a.TenantID, a.Country, in.CityID, p[2].ID); e != nil {
			return e
		}
	}
	old, e := getVendor(ctx, tx, a.TenantID, a.Country, target)
	if e != nil && !errors.Is(e, ErrIncomplete) {
		return e
	}
	if old.Revision != in.ExpectedRevision {
		return ErrConflict
	}
	if old.Revision > 0 {
		if e = history(ctx, tx, a, "VENDOR", target, old.Revision, old, now); e != nil {
			return e
		}
	}
	ids := []string{}
	for _, g := range states {
		ids = append(ids, g.ID)
	}
	v := VendorReach{target, old.Revision + 1, r, in.Tier, in.CityID, in.Coordinates, ids, in.EvidenceReference, in.ValidUntil.UTC(), true}
	b, _ := json.Marshal(v)
	_, e = tx.Exec(ctx, `INSERT INTO configuration.vendor_geographic_reach(tenant_id,country,vendor_id,revision,city_id,active,valid_until,snapshot) VALUES($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT(tenant_id,country,vendor_id) DO UPDATE SET revision=EXCLUDED.revision,city_id=EXCLUDED.city_id,active=EXCLUDED.active,valid_until=EXCLUDED.valid_until,snapshot=EXCLUDED.snapshot`, a.TenantID, a.Country, target, v.Revision, v.CityID, v.Active, v.ValidUntil, b)
	return e
}
func (s *Service) setDelivery(ctx context.Context, tx pgx.Tx, a Authorization, target string, raw []byte, now time.Time) error {
	var in DeliveryLocationInput
	if !decode(raw, &in) || !coordinatesPresent(raw) || in.ExpectedRevision < 0 || in.AddressRevision < 1 || !id(in.CustomerID) || !id(in.CityID) || !validCoordinates(in.Coordinates) || !evidenceOK(in.EvidenceReference) || !validUntil(in.ValidUntil, now) {
		return ErrInvalid
	}
	r, fp, code, e := s.addressAuthority(ctx, tx, Scope{a.TenantID, a.Country, in.CustomerID}, target)
	if e != nil {
		return e
	}
	if r != in.AddressRevision {
		return ErrConflict
	}
	if _, e = path(ctx, tx, a.TenantID, a.Country, in.CityID); e != nil {
		return e
	}
	if e = postalCity(ctx, tx, a.TenantID, a.Country, code, in.CityID); e != nil {
		return e
	}
	old, e := getDelivery(ctx, tx, a.TenantID, a.Country, target)
	if e != nil && !errors.Is(e, ErrIncomplete) {
		return e
	}
	if old.Revision != in.ExpectedRevision {
		return ErrConflict
	}
	if old.Revision > 0 {
		if old.CustomerID != in.CustomerID {
			return ErrConflict
		}
		if e = history(ctx, tx, a, "DELIVERY", target, old.Revision, old, now); e != nil {
			return e
		}
	}
	v := DeliveryLocation{target, in.CustomerID, old.Revision + 1, r, fp, in.CityID, in.Coordinates, in.EvidenceReference, in.ValidUntil.UTC(), true}
	b, _ := json.Marshal(v)
	_, e = tx.Exec(ctx, `INSERT INTO configuration.delivery_geographic_locations(tenant_id,country,address_id,customer_id,revision,city_id,active,valid_until,snapshot) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9) ON CONFLICT(tenant_id,country,address_id) DO UPDATE SET revision=EXCLUDED.revision,city_id=EXCLUDED.city_id,active=EXCLUDED.active,valid_until=EXCLUDED.valid_until,snapshot=EXCLUDED.snapshot`, a.TenantID, a.Country, target, v.CustomerID, v.Revision, v.CityID, v.Active, v.ValidUntil, b)
	return e
}
func (s *Service) revoke(ctx context.Context, tx pgx.Tx, a Authorization, action, target string, raw []byte, now time.Time) error {
	var in RevokeInput
	if !decode(raw, &in) || in.ExpectedRevision < 1 {
		return ErrInvalid
	}
	if action == RevokeVendorReach {
		v, e := getVendor(ctx, tx, a.TenantID, a.Country, target)
		if e != nil {
			return e
		}
		if v.Revision != in.ExpectedRevision {
			return ErrConflict
		}
		if e = history(ctx, tx, a, "VENDOR", target, v.Revision, v, now); e != nil {
			return e
		}
		v.Revision++
		v.Active = false
		b, _ := json.Marshal(v)
		_, e = tx.Exec(ctx, `UPDATE configuration.vendor_geographic_reach SET active=false,revision=$4,snapshot=$5 WHERE tenant_id=$1 AND country=$2 AND vendor_id=$3`, a.TenantID, a.Country, target, v.Revision, b)
		return e
	}
	v, e := getDelivery(ctx, tx, a.TenantID, a.Country, target)
	if e != nil {
		return e
	}
	if v.Revision != in.ExpectedRevision {
		return ErrConflict
	}
	if e = history(ctx, tx, a, "DELIVERY", target, v.Revision, v, now); e != nil {
		return e
	}
	v.Revision++
	v.Active = false
	b, _ := json.Marshal(v)
	_, e = tx.Exec(ctx, `UPDATE configuration.delivery_geographic_locations SET active=false,revision=$4,snapshot=$5 WHERE tenant_id=$1 AND country=$2 AND address_id=$3`, a.TenantID, a.Country, target, v.Revision, b)
	return e
}

// Distance uses the IUGG mean Earth radius and compares the unrounded great
// circle distance with the radius. The displayed metre value is rounded up.
func distance(a, b Coordinates) float64 {
	const rad = math.Pi / 180000000
	lat1, lat2 := float64(a.Latitude)*rad, float64(b.Latitude)*rad
	dlat := lat2 - lat1
	dlon := float64(b.Longitude-a.Longitude) * rad
	h := math.Sin(dlat/2)*math.Sin(dlat/2) + math.Cos(lat1)*math.Cos(lat2)*math.Sin(dlon/2)*math.Sin(dlon/2)
	h = math.Max(0, math.Min(1, h))
	return 6371008.8 * 2 * math.Atan2(math.Sqrt(h), math.Sqrt(1-h))
}

// GreatCircleDistanceMeters shares the same unrounded geographic boundary rule
// with facility routing; callers must never pass a client-computed distance.
func GreatCircleDistanceMeters(a, b Coordinates) (float64, error) {
	if !validCoordinates(a) || !validCoordinates(b) {
		return 0, ErrInvalid
	}
	return distance(a, b), nil
}

// GeographyPathInTransaction returns the current four-level canonical path.
// The organization lock remains held through the caller's transaction commit.
func GeographyPathInTransaction(ctx context.Context, tx pgx.Tx, tenant, country, cityID string) ([]GeographyRevision, error) {
	if !scopeOK(tenant, country) || !id(cityID) {
		return nil, ErrInvalid
	}
	if _, e := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1,0))`, "organization:"+tenant); e != nil {
		return nil, e
	}
	return path(ctx, tx, tenant, country, cityID)
}
