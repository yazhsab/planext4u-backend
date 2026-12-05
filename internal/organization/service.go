package organization

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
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
func (s *Service) Ready(ctx context.Context) error {
	var ready bool
	err := s.pool.QueryRow(ctx, `SELECT to_regclass('configuration.organization_commands') IS NOT NULL AND to_regclass('configuration.geography_nodes') IS NOT NULL
 AND to_regclass('configuration.reporting_nodes') IS NOT NULL AND to_regclass('configuration.reporting_memberships') IS NOT NULL
 AND to_regclass('identity.organization_subjects') IS NOT NULL`).Scan(&ready)
	if err != nil {
		return err
	}
	if !ready {
		return ErrIncomplete
	}
	return nil
}

func validID(v string) bool { id, e := uuid.Parse(v); return e == nil && id != uuid.Nil }
func validScope(tenant, country string) bool {
	return validID(tenant) && regexp.MustCompile(`^[A-Z]{2}$`).MatchString(country)
}
func validName(v string) bool {
	if v == "" || utf8.RuneCountInString(v) > 160 || !utf8.ValidString(v) {
		return false
	}
	for _, r := range v {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}
func decode(raw []byte, out any) bool {
	if len(raw) > 65536 {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	return d.Decode(out) == nil && d.Decode(new(any)) == io.EOF
}
func databaseError(err error) error {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		switch pg.Code {
		case "23505", "23503":
			return ErrConflict
		case "23514", "22003", "22001":
			return ErrInvalid
		}
	}
	return err
}

func (s *Service) Apply(ctx context.Context, a Authorization, action, target string, raw []byte) error {
	a.Reason = strings.TrimSpace(a.Reason)
	if !validScope(a.TenantID, a.Country) || !validID(a.RequestedBy) || !validID(a.ApprovedBy) || a.RequestedBy == a.ApprovedBy || utf8.RuneCountInString(a.Reason) < 8 || utf8.RuneCountInString(a.Reason) > 500 || !regexp.MustCompile(`^[A-Za-z0-9._:-]{8,160}$`).MatchString(a.ChangeID) {
		return ErrForbidden
	}
	if !validID(target) || len(raw) > 65536 || !json.Valid(raw) {
		return ErrInvalid
	}
	encoded, _ := json.Marshal(struct {
		Authorization  Authorization
		Action, Target string
		Payload        json.RawMessage
	}{a, action, target, raw})
	digest := sha256.Sum256(encoded)
	fingerprint := hex.EncodeToString(digest[:])
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "organization:"+a.TenantID); err != nil {
		return err
	}
	var previous, tenant, country string
	err = tx.QueryRow(ctx, `SELECT fingerprint,tenant_id::text,country FROM configuration.organization_commands WHERE change_id=$1`, a.ChangeID).Scan(&previous, &tenant, &country)
	if err == nil {
		if previous != fingerprint || tenant != a.TenantID || country != a.Country {
			return ErrConflict
		}
		return nil
	}
	if err != pgx.ErrNoRows {
		return err
	}
	now := s.clock().UTC()
	switch action {
	case CreateGeography:
		err = s.createGeography(ctx, tx, a, target, raw, now)
	case UpdateGeography:
		err = s.updateGeography(ctx, tx, a, target, raw, now)
	case ReparentGeography:
		err = s.reparentGeography(ctx, tx, a, target, raw, now)
	case CreateReportingNode:
		err = s.createReporting(ctx, tx, a, target, raw, now)
	case UpdateReportingNode:
		err = s.updateReporting(ctx, tx, a, target, raw, now)
	case ReparentReportingNode:
		err = s.reparentReporting(ctx, tx, a, target, raw, now)
	case AssignReportingMember:
		err = s.assignMember(ctx, tx, a, target, raw, now)
	case EndReportingMember:
		err = s.endMember(ctx, tx, a, target, raw, now)
	default:
		return ErrInvalid
	}
	if err != nil {
		return databaseError(err)
	}
	_, err = tx.Exec(ctx, `INSERT INTO configuration.organization_commands(change_id,tenant_id,country,fingerprint,requested_by,approved_by,action,target_id,reason,global_authority,payload,created_at)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`, a.ChangeID, a.TenantID, a.Country, fingerprint, a.RequestedBy, a.ApprovedBy, action, target, a.Reason, a.GlobalAuthority, raw, now)
	if err != nil {
		return databaseError(err)
	}
	return databaseError(tx.Commit(ctx))
}

func saveHistory(ctx context.Context, tx pgx.Tx, a Authorization, kind, id, country string, revision int64, value any, now time.Time) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO configuration.organization_history(tenant_id,country,entity_kind,entity_id,revision,snapshot,superseded_at,change_id) VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, a.TenantID, country, kind, id, revision, raw, now, a.ChangeID)
	return err
}

type queryRow interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}
type querier interface {
	queryRow
	Query(context.Context, string, ...any) (pgx.Rows, error)
}
