package classifiedgeo

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"io"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

type Service struct {
	pool  *pgxpool.Pool
	clock func() time.Time
}

func NewService(pool *pgxpool.Pool, clock func() time.Time) (*Service, error) {
	if pool == nil || clock == nil {
		return nil, ErrInvalid
	}
	return &Service{pool, clock}, nil
}
func id(s string) bool       { v, e := uuid.Parse(s); return e == nil && v != uuid.Nil && v.String() == s }
func scope(t, c string) bool { return id(t) && regexp.MustCompile(`^[A-Z]{2}$`).MatchString(c) }
func name(s string) bool {
	if s != strings.TrimSpace(s) || utf8.RuneCountInString(s) < 2 || utf8.RuneCountInString(s) > 160 || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}
func decode(raw []byte, v any) bool {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	return len(raw) <= 65536 && d.Decode(v) == nil && d.Decode(new(any)) == io.EOF
}
func mapped(err error) error {
	var p *pgconn.PgError
	if errors.As(err, &p) {
		if p.Code == "23505" || p.Code == "23503" {
			return ErrConflict
		}
		if p.Code == "23514" || p.Code == "22003" {
			return ErrInvalid
		}
	}
	return err
}
func (s *Service) Ready(ctx context.Context) error {
	var ready bool
	err := s.pool.QueryRow(ctx, `SELECT COALESCE(has_table_privilege(to_regclass('configuration.classified_city_geography'),'SELECT'),false) AND COALESCE(has_table_privilege(to_regclass('configuration.classified_geography_options'),'SELECT'),false)`).Scan(&ready)
	if err != nil {
		return err
	}
	if !ready {
		return ErrUnavailable
	}
	return nil
}
func (s *Service) Apply(ctx context.Context, a Authorization, action, target string, raw []byte) error {
	if !scope(a.TenantID, a.Country) || !id(a.RequestedBy) || !id(a.ApprovedBy) || a.RequestedBy == a.ApprovedBy || !regexp.MustCompile(`^[A-Za-z0-9._:-]{8,160}$`).MatchString(a.ChangeID) || len(strings.TrimSpace(a.Reason)) < 8 || len(a.Reason) > 500 {
		return ErrForbidden
	}
	if !id(target) || !json.Valid(raw) || len(raw) > 65536 {
		return ErrInvalid
	}
	encoded, _ := json.Marshal(struct {
		Authorization  Authorization
		Action, Target string
		Input          json.RawMessage
	}{a, action, target, raw})
	sum := sha256.Sum256(encoded)
	fingerprint := hex.EncodeToString(sum[:])
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1,0))`, "organization:"+a.TenantID); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "commercialgeo:"+a.TenantID); err != nil {
		return err
	}
	var previous string
	err = tx.QueryRow(ctx, `SELECT fingerprint FROM configuration.classified_geo_commands WHERE change_id=$1`, a.ChangeID).Scan(&previous)
	if err == nil {
		if previous != fingerprint {
			return ErrConflict
		}
		return nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	now := s.clock().UTC()
	before, after := json.RawMessage(`{}`), json.RawMessage(`{}`)
	switch action {
	case CreateArea:
		var v AreaInput
		if !decode(raw, &v) || v.ID != target || !id(v.ParentID) || (v.Kind != "DISTRICT" && v.Kind != "NEIGHBORHOOD") || !regexp.MustCompile(`^[A-Z0-9][A-Z0-9_-]{1,39}$`).MatchString(v.Code) || !name(v.Name) {
			return ErrInvalid
		}
		_, err = tx.Exec(ctx, `INSERT INTO configuration.geography_areas(id,tenant_id,country,kind,parent_geography_id,code,name,created_at,updated_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$8)`, target, a.TenantID, a.Country, v.Kind, v.ParentID, v.Code, v.Name, now)
		if err == nil {
			err = tx.QueryRow(ctx, `SELECT to_jsonb(a) FROM configuration.geography_areas a WHERE id=$1`, target).Scan(&after)
		}
	case UpdateArea:
		var v AreaUpdate
		if !decode(raw, &v) || v.AreaID != target || v.ExpectedRevision < 1 || !name(v.Name) {
			return ErrInvalid
		}
		err = tx.QueryRow(ctx, `SELECT to_jsonb(a) FROM configuration.geography_areas a WHERE tenant_id=$1 AND country=$2 AND id=$3 AND revision=$4 FOR UPDATE`, a.TenantID, a.Country, target, v.ExpectedRevision).Scan(&before)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrConflict
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE configuration.geography_areas SET name=$2,active=$3,revision=revision+1,updated_at=$4 WHERE id=$1`, target, v.Name, v.Active, now)
		if err == nil {
			err = tx.QueryRow(ctx, `SELECT to_jsonb(a) FROM configuration.geography_areas a WHERE id=$1`, target).Scan(&after)
		}
	case AssignDistrict:
		var v DistrictInput
		if !decode(raw, &v) || v.CityID != target || v.ExpectedRevision < 0 || (v.DistrictID != "" && !id(v.DistrictID)) {
			return ErrInvalid
		}
		var valid bool
		err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM configuration.geography_nodes c WHERE c.tenant_id=$1 AND c.country=$2 AND c.id=$3 AND c.kind='CITY' AND($4='' OR EXISTS(SELECT 1 FROM configuration.geography_areas d WHERE d.tenant_id=c.tenant_id AND d.country=c.country AND d.id=NULLIF($4,'')::uuid AND d.kind='DISTRICT' AND d.active AND d.parent_geography_id=c.parent_id)))`, a.TenantID, a.Country, target, v.DistrictID).Scan(&valid)
		if err != nil {
			return err
		}
		if !valid {
			return ErrConflict
		}
		var revision int64
		err = tx.QueryRow(ctx, `SELECT revision,to_jsonb(a) FROM configuration.city_district_assignments a WHERE tenant_id=$1 AND country=$2 AND city_id=$3 FOR UPDATE`, a.TenantID, a.Country, target).Scan(&revision, &before)
		if errors.Is(err, pgx.ErrNoRows) {
			revision = 0
			before = json.RawMessage(`{}`)
		} else if err != nil {
			return err
		}
		if revision != v.ExpectedRevision {
			return ErrConflict
		}
		_, err = tx.Exec(ctx, `INSERT INTO configuration.city_district_assignments(tenant_id,country,city_id,district_id,revision,updated_at) VALUES($1,$2,$3,NULLIF($4,'')::uuid,1,$5) ON CONFLICT(tenant_id,country,city_id) DO UPDATE SET district_id=EXCLUDED.district_id,revision=city_district_assignments.revision+1,updated_at=EXCLUDED.updated_at`, a.TenantID, a.Country, target, v.DistrictID, now)
		if err == nil {
			err = tx.QueryRow(ctx, `SELECT to_jsonb(a) FROM configuration.city_district_assignments a WHERE tenant_id=$1 AND country=$2 AND city_id=$3`, a.TenantID, a.Country, target).Scan(&after)
		}
	default:
		return ErrInvalid
	}
	if err != nil {
		return mapped(err)
	}
	_, err = tx.Exec(ctx, `INSERT INTO configuration.classified_geo_commands(change_id,tenant_id,country,requested_by,approved_by,action,target_id,fingerprint,reason,payload,before_snapshot,after_snapshot,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`, a.ChangeID, a.TenantID, a.Country, a.RequestedBy, a.ApprovedBy, action, target, fingerprint, a.Reason, raw, before, after, now)
	if err != nil {
		return mapped(err)
	}
	return mapped(tx.Commit(ctx))
}
