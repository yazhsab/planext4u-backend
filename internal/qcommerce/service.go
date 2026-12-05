package qcommerce

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/catalog"
	"github.com/yazhsab/planext4u-backend/internal/commercialgeo"
	"github.com/yazhsab/planext4u-backend/internal/inventory"
	"github.com/yazhsab/planext4u-backend/internal/participantguard"
)

type Service struct {
	newActivity bool
	pool        *pgxpool.Pool
	clock       func() time.Time
	geo         *commercialgeo.Service
}

func NewService(pool *pgxpool.Pool, clock func() time.Time) (*Service, error) {
	if pool == nil || clock == nil {
		return nil, ErrInvalid
	}
	g, _ := commercialgeo.NewService(pool, clock)
	return &Service{pool: pool, clock: clock, geo: g}, nil
}
func (s *Service) Ready(ctx context.Context) error {
	var ok bool
	e := s.pool.QueryRow(ctx, `SELECT to_regclass('inventory.facility_stock') IS NOT NULL AND to_regclass('inventory.facility_reservation_sources') IS NOT NULL AND to_regclass('catalog.qcommerce_variant_authority') IS NOT NULL AND to_regclass('fulfillment.qcommerce_rider_authority') IS NOT NULL AND to_regclass('identity.qcommerce_rider_subjects') IS NOT NULL`).Scan(&ok)
	if e != nil {
		return e
	}
	if !ok {
		return ErrUnavailable
	}
	return s.geo.Ready(ctx)
}
func id(v string) bool       { u, e := uuid.Parse(v); return e == nil && u != uuid.Nil && u.String() == v }
func scope(t, c string) bool { return id(t) && regexp.MustCompile(`^[A-Z]{2}$`).MatchString(c) }
func key(v string) bool      { return regexp.MustCompile(`^[A-Za-z0-9._:/-]{8,160}$`).MatchString(v) }
func hash(v any) string {
	b, _ := json.Marshal(v)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}
func decode(raw []byte, v any) bool {
	if len(raw) > 131072 {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	return d.Decode(v) == nil && d.Decode(new(any)) == io.EOF
}
func postal(v string) string {
	return strings.ToUpper(strings.NewReplacer(" ", "", "-", "").Replace(v))
}
func dbError(e error) error {
	var p *pgconn.PgError
	if errors.As(e, &p) {
		switch p.Code {
		case "23505", "23503":
			return ErrConflict
		case "23514", "22003", "22001":
			return ErrInvalid
		}
	}
	return e
}
func lock(ctx context.Context, tx pgx.Tx, t string, write bool) error {
	for _, k := range []string{"organization:", "commercialgeo:"} {
		if _, e := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1,0))`, k+t); e != nil {
			return e
		}
	}
	f := `SELECT pg_advisory_xact_lock_shared(hashtextextended($1,0))`
	if write {
		f = `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`
	}
	_, e := tx.Exec(ctx, f, "qcommerce:"+t)
	return e
}
func (s *Service) Apply(ctx context.Context, a Authorization, action, target string, raw []byte) error {
	a.Reason = strings.TrimSpace(a.Reason)
	if ctx == nil || !scope(a.TenantID, a.Country) || !id(a.RequestedBy) || !id(a.ApprovedBy) || a.RequestedBy == a.ApprovedBy || utf8.RuneCountInString(a.Reason) < 8 || utf8.RuneCountInString(a.Reason) > 500 || !key(a.ChangeID) {
		return ErrForbidden
	}
	if !id(target) || !json.Valid(raw) || len(raw) > 131072 {
		return ErrInvalid
	}
	fp := hash(struct {
		Auth           Authorization
		Action, Target string
		Payload        json.RawMessage
	}{a, action, target, raw})
	tx, e := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	if e = lock(ctx, tx, a.TenantID, true); e != nil {
		return e
	}
	var old string
	e = tx.QueryRow(ctx, `SELECT fingerprint FROM inventory.facility_commands WHERE change_id=$1`, a.ChangeID).Scan(&old)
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
	case SetFacility:
		e = s.setFacility(ctx, tx, a, target, raw, now)
	case ReceiveStock:
		e = s.receive(ctx, tx, a, target, raw, now)
	case TransferStock:
		e = s.transfer(ctx, tx, a, target, raw, now)
	case ReconcileStock:
		e = s.reconcileStock(ctx, tx, a, target, raw, now)
	default:
		return ErrInvalid
	}
	if e != nil {
		return dbError(e)
	}
	_, e = tx.Exec(ctx, `INSERT INTO inventory.facility_commands(change_id,tenant_id,country,requested_by,approved_by,action,target_id,fingerprint,reason,payload,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`, a.ChangeID, a.TenantID, a.Country, a.RequestedBy, a.ApprovedBy, action, target, fp, a.Reason, raw, now)
	if e != nil {
		return dbError(e)
	}
	return dbError(tx.Commit(ctx))
}
func facility(ctx context.Context, tx pgx.Tx, t, c, f string) (Facility, error) {
	var b []byte
	e := tx.QueryRow(ctx, `SELECT snapshot FROM inventory.facilities WHERE tenant_id=$1 AND country=$2 AND id=$3`, t, c, f).Scan(&b)
	if e == pgx.ErrNoRows {
		return Facility{}, ErrUnavailable
	}
	var v Facility
	if e == nil {
		e = json.Unmarshal(b, &v)
	}
	return v, e
}
func (s *Service) setFacility(ctx context.Context, tx pgx.Tx, a Authorization, target string, raw []byte, now time.Time) error {
	var in FacilityInput
	if !decode(raw, &in) || in.ExpectedRevision < 0 || (in.Kind != "WAREHOUSE" && in.Kind != "MICRO_HUB") || in.Name == "" || utf8.RuneCountInString(in.Name) > 160 || !id(in.CityID) || in.RadiusMeters < 1 || in.RadiusMeters > 200000 || !key(in.EvidenceReference) || !in.ValidUntil.After(now) || in.ValidUntil.After(now.Add(366*24*time.Hour)) || len(in.PostalCodes) == 0 || len(in.PostalCodes) > 1000 || len(in.RiderIDs) > 100 {
		return ErrInvalid
	}
	var fields map[string]json.RawMessage
	json.Unmarshal(raw, &fields)
	var coords map[string]json.RawMessage
	json.Unmarshal(fields["coordinates"], &coords)
	if len(coords) != 2 || coords["latitude_microdegrees"] == nil || coords["longitude_microdegrees"] == nil || string(coords["latitude_microdegrees"]) == "null" || string(coords["longitude_microdegrees"]) == "null" {
		return ErrInvalid
	}
	if _, e := commercialgeo.GreatCircleDistanceMeters(in.Coordinates, in.Coordinates); e != nil {
		return ErrInvalid
	}
	if _, e := commercialgeo.GeographyPathInTransaction(ctx, tx, a.TenantID, a.Country, in.CityID); e != nil {
		return ErrUnavailable
	}
	parentRevision := int64(0)
	if in.Kind == "MICRO_HUB" {
		if !id(in.ParentID) {
			return ErrInvalid
		}
		p, e := facility(ctx, tx, a.TenantID, a.Country, in.ParentID)
		if e != nil {
			return e
		}
		if p.Kind != "WAREHOUSE" || !p.Active || !now.Before(p.ValidUntil) {
			return ErrUnavailable
		}
		parentRevision = p.Revision
	} else if in.ParentID != "" {
		return ErrInvalid
	}
	codes := []string{}
	seen := map[string]bool{}
	for _, code := range in.PostalCodes {
		code = postal(code)
		if !regexp.MustCompile(`^[A-Z0-9]{3,12}$`).MatchString(code) || seen[code] {
			return ErrInvalid
		}
		seen[code] = true
		var ok bool
		e := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM configuration.geography_postal_codes WHERE tenant_id=$1 AND country=$2 AND postal_code=$3 AND node_id=$4)`, a.TenantID, a.Country, code, in.CityID).Scan(&ok)
		if e != nil {
			return e
		}
		if !ok {
			return ErrUnavailable
		}
		codes = append(codes, code)
	}
	sort.Strings(codes)
	riders := append([]string{}, in.RiderIDs...)
	sort.Strings(riders)
	for i, r := range riders {
		if !id(r) || i > 0 && r == riders[i-1] {
			return ErrInvalid
		}
		if _, e := rider(ctx, tx, a.TenantID, a.Country, r, "", s.newActivity && in.Active); e != nil {
			return e
		}
	}
	old, e := facility(ctx, tx, a.TenantID, a.Country, target)
	if e != nil && !errors.Is(e, ErrUnavailable) {
		return e
	}
	if old.Revision != in.ExpectedRevision {
		return ErrConflict
	}
	if old.Revision > 0 {
		if old.Kind != in.Kind || old.ParentID != in.ParentID {
			return ErrConflict
		}
		b, _ := json.Marshal(old)
		if _, e = tx.Exec(ctx, `INSERT INTO inventory.facility_history(tenant_id,country,facility_id,revision,snapshot,change_id,created_at) VALUES($1,$2,$3,$4,$5,$6,$7)`, a.TenantID, a.Country, target, old.Revision, b, a.ChangeID, now); e != nil {
			return e
		}
	}
	v := Facility{ID: target, Revision: old.Revision + 1, Kind: in.Kind, ParentID: in.ParentID, ParentRevision: parentRevision, Name: in.Name, CityID: in.CityID, Coordinates: in.Coordinates, RadiusMeters: in.RadiusMeters, PostalCodes: codes, RiderIDs: riders, EvidenceReference: in.EvidenceReference, ValidUntil: in.ValidUntil.UTC(), Active: in.Active}
	b, _ := json.Marshal(v)
	result, e := tx.Exec(ctx, `INSERT INTO inventory.facilities(id,tenant_id,country,kind,parent_id,revision,active,snapshot) VALUES($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT(id) DO UPDATE SET revision=EXCLUDED.revision,active=EXCLUDED.active,snapshot=EXCLUDED.snapshot WHERE facilities.tenant_id=EXCLUDED.tenant_id AND facilities.country=EXCLUDED.country`, target, a.TenantID, a.Country, in.Kind, nullID(in.ParentID), v.Revision, v.Active, b)
	if e != nil {
		return e
	}
	if result.RowsAffected() != 1 {
		return ErrConflict
	}
	return nil
}
func nullID(v string) any {
	if v == "" {
		return nil
	}
	return v
}
func normalize(lines []inventory.Line) ([]inventory.Line, error) {
	return normalizeMaximum(lines, 999)
}
func normalizeMaximum(lines []inventory.Line, maximum int) ([]inventory.Line, error) {
	if len(lines) == 0 || len(lines) > 100 {
		return nil, ErrInvalid
	}
	out := append([]inventory.Line{}, lines...)
	sort.Slice(out, func(i, j int) bool { return out[i].VariantID < out[j].VariantID })
	for i, l := range out {
		if !id(l.VariantID) || l.Quantity < 1 || l.Quantity > maximum || i > 0 && l.VariantID == out[i-1].VariantID {
			return nil, ErrInvalid
		}
	}
	return out, nil
}
func product(ctx context.Context, tx pgx.Tx, t, c, v string) (ProductAuthority, error) {
	filter, _ := json.Marshal([]map[string]string{{"id": v}})
	rows, e := tx.Query(ctx, `SELECT id::text,version,title FROM catalog.qcommerce_variant_authority WHERE tenant_id=$1 AND country=$2 AND title->'variants' @> $3::jsonb ORDER BY id LIMIT 2`, t, c, filter)
	if e != nil {
		return ProductAuthority{}, e
	}
	defer rows.Close()
	count := 0
	var out ProductAuthority
	for rows.Next() {
		var itemID string
		var rev int64
		var raw []byte
		if e = rows.Scan(&itemID, &rev, &raw); e != nil {
			return out, e
		}
		var item catalog.Item
		if json.Unmarshal(raw, &item) != nil || item.ID != itemID || !item.Available || !scope(t, c) || !id(item.VendorID) {
			return out, ErrUnavailable
		}
		found := 0
		for _, variant := range item.Variants {
			if variant.ID == v {
				if !variant.Available {
					return out, ErrUnavailable
				}
				found++
			}
		}
		if found != 1 {
			return out, ErrUnavailable
		}
		count++
		out = ProductAuthority{itemID, v, item.VendorID, rev}
	}
	if e = rows.Err(); e != nil {
		return out, e
	}
	if count != 1 {
		return out, ErrUnavailable
	}
	return out, nil
}
func rider(ctx context.Context, tx pgx.Tx, t, c, r, postal string, newActivity ...bool) (RiderAuthority, error) {
	if len(newActivity) > 0 && newActivity[0] {
		if e := participantguard.CheckNewActivity(ctx, tx, t, c, r); e != nil {
			if errors.Is(e, participantguard.ErrDenied) {
				return RiderAuthority{}, ErrUnavailable
			}
			return RiderAuthority{}, e
		}
	}
	var revision int64
	var zones []string
	e := tx.QueryRow(ctx, `SELECT p.revision,p.zones FROM fulfillment.qcommerce_rider_authority p WHERE p.tenant_id=$1 AND p.country=$2 AND p.rider_identity_id=$3 AND p.status='APPROVED' AND p.bank_status='VERIFIED' AND EXISTS(SELECT 1 FROM identity.qcommerce_rider_subjects s WHERE s.tenant_id=$4 AND s.id=$5) AND identity.participant_is_operational($4,$2,$5)`, t, c, r, t, r).Scan(&revision, &zones)
	if e == pgx.ErrNoRows {
		return RiderAuthority{}, ErrUnavailable
	}
	if e != nil {
		return RiderAuthority{}, e
	}
	if postal != "" {
		found := false
		for _, z := range zones {
			if z == postal {
				found = true
			}
		}
		if !found {
			return RiderAuthority{}, ErrUnavailable
		}
	}
	return RiderAuthority{r, revision}, nil
}
func stock(ctx context.Context, tx pgx.Tx, t, c, f, v string, forUpdate bool) (int64, error) {
	q := `SELECT available_quantity FROM inventory.facility_stock WHERE tenant_id=$1 AND country=$2 AND facility_id=$3 AND variant_id=$4`
	if forUpdate {
		q += ` FOR UPDATE`
	}
	var available int64
	e := tx.QueryRow(ctx, q, t, c, f, v).Scan(&available)
	if e == pgx.ErrNoRows {
		return 0, ErrUnavailable
	}
	if e != nil {
		return 0, e
	}
	var ledger int64
	e = tx.QueryRow(ctx, `SELECT COALESCE(sum(delta),0) FROM inventory.facility_stock_ledger WHERE tenant_id=$1 AND country=$2 AND facility_id=$3 AND variant_id=$4`, t, c, f, v).Scan(&ledger)
	if e != nil {
		return 0, e
	}
	if available != ledger {
		return 0, ErrConflict
	}
	return available, nil
}
func post(ctx context.Context, tx pgx.Tx, a Authorization, f, v string, delta int, kind, reference string, now time.Time) error {
	r, e := tx.Exec(ctx, `UPDATE inventory.facility_stock SET available_quantity=available_quantity+$5,revision=revision+1,updated_at=$6 WHERE tenant_id=$1 AND country=$2 AND facility_id=$3 AND variant_id=$4 AND available_quantity+$5 BETWEEN 0 AND 2147483647`, a.TenantID, a.Country, f, v, delta, now)
	if e != nil {
		return e
	}
	if r.RowsAffected() != 1 {
		return ErrUnavailable
	}
	_, e = tx.Exec(ctx, `INSERT INTO inventory.facility_stock_ledger(tenant_id,country,facility_id,variant_id,delta,kind,change_id,reference,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, a.TenantID, a.Country, f, v, delta, kind, a.ChangeID, reference, now)
	return e
}
func (s *Service) receive(ctx context.Context, tx pgx.Tx, a Authorization, target string, raw []byte, now time.Time) error {
	var in ReceiveInput
	if !decode(raw, &in) || !key(in.Reference) {
		return ErrInvalid
	}
	lines, e := normalizeMaximum(in.Lines, 1000000)
	if e != nil {
		return e
	}
	f, e := facility(ctx, tx, a.TenantID, a.Country, target)
	if e != nil {
		return e
	}
	if !f.Active || !now.Before(f.ValidUntil) {
		return ErrUnavailable
	}
	if _, e = tx.Exec(ctx, `INSERT INTO inventory.facility_movements(change_id,tenant_id,country,kind,reference) VALUES($1,$2,$3,'RECEIVE',$4)`, a.ChangeID, a.TenantID, a.Country, in.Reference); e != nil {
		return e
	}
	for _, l := range lines {
		if _, e = product(ctx, tx, a.TenantID, a.Country, l.VariantID); e != nil {
			return e
		}
		if _, e = tx.Exec(ctx, `INSERT INTO inventory.facility_stock(tenant_id,country,facility_id,variant_id,available_quantity,revision,updated_at) VALUES($1,$2,$3,$4,0,1,$5) ON CONFLICT DO NOTHING`, a.TenantID, a.Country, target, l.VariantID, now); e != nil {
			return e
		}
		if _, e = stock(ctx, tx, a.TenantID, a.Country, target, l.VariantID, true); e != nil {
			return e
		}
		if e = post(ctx, tx, a, target, l.VariantID, l.Quantity, "RECEIVE", in.Reference, now); e != nil {
			return e
		}
	}
	return nil
}
func (s *Service) transfer(ctx context.Context, tx pgx.Tx, a Authorization, target string, raw []byte, now time.Time) error {
	var in TransferInput
	if !decode(raw, &in) || !key(in.Reference) || !id(in.DestinationID) || in.DestinationID == target {
		return ErrInvalid
	}
	lines, e := normalizeMaximum(in.Lines, 1000000)
	if e != nil {
		return e
	}
	for _, fID := range []string{target, in.DestinationID} {
		f, e := facility(ctx, tx, a.TenantID, a.Country, fID)
		if e != nil {
			return e
		}
		if !f.Active || !now.Before(f.ValidUntil) {
			return ErrUnavailable
		}
	}
	if _, e = tx.Exec(ctx, `INSERT INTO inventory.facility_movements(change_id,tenant_id,country,kind,reference) VALUES($1,$2,$3,'TRANSFER',$4)`, a.ChangeID, a.TenantID, a.Country, in.Reference); e != nil {
		return e
	}
	// Governance holds the exclusive tenant routing lock. Reservations take its
	// shared form; stock transfers cannot race a reserve or each other.
	for _, l := range lines {
		if _, e = tx.Exec(ctx, `INSERT INTO inventory.facility_stock(tenant_id,country,facility_id,variant_id,available_quantity,revision,updated_at) VALUES($1,$2,$3,$4,0,1,$5) ON CONFLICT DO NOTHING`, a.TenantID, a.Country, in.DestinationID, l.VariantID, now); e != nil {
			return e
		}
		available, e := stock(ctx, tx, a.TenantID, a.Country, target, l.VariantID, true)
		if e != nil {
			return e
		}
		if available < int64(l.Quantity) {
			return ErrUnavailable
		}
		if _, e = stock(ctx, tx, a.TenantID, a.Country, in.DestinationID, l.VariantID, true); e != nil {
			return e
		}
		if e = post(ctx, tx, a, target, l.VariantID, -l.Quantity, "TRANSFER_OUT", in.Reference, now); e != nil {
			return e
		}
		if e = post(ctx, tx, a, in.DestinationID, l.VariantID, l.Quantity, "TRANSFER_IN", in.Reference, now); e != nil {
			return e
		}
	}
	return nil
}
