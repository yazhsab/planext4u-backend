package supplierterms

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
	"github.com/yazhsab/planext4u-backend/internal/financial"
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
	err := s.pool.QueryRow(ctx, `SELECT to_regclass('configuration.supplier_settlement_policies') IS NOT NULL AND to_regclass('configuration.supplier_settlement_heads') IS NOT NULL AND to_regclass('configuration.supplier_settlement_commands') IS NOT NULL AND to_regclass('configuration.vendor_geographic_reach') IS NOT NULL AND to_regclass('supply.geographic_vendor_authority') IS NOT NULL`).Scan(&ready)
	if err != nil {
		return err
	}
	if !ready {
		return ErrUnavailable
	}
	return nil
}
func id(v string) bool                { u, e := uuid.Parse(v); return e == nil && u != uuid.Nil && u.String() == v }
func countryCurrency(c string) string { return map[string]string{"IN": "INR", "NG": "NGN"}[c] }
func grossBasis(kind string) string {
	return map[string]string{"FOOD": "ITEM_SUBTOTAL", "BOOKING": "FULL_SERVICE_PRICE"}[kind]
}
func tierValid(v string) bool {
	for _, t := range financial.VendorTiers() {
		if t.Name == v {
			return true
		}
	}
	return false
}
func hash(v any) string {
	raw, _ := json.Marshal(v)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
func decode(raw []byte, v any) bool {
	if len(raw) > 65536 {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	return d.Decode(v) == nil && d.Decode(new(any)) == io.EOF
}
func validPolicy(p PolicyInput, country string) bool {
	if p.ExpectedRevision < 0 || p.Currency != countryCurrency(country) || p.Currency == "" || grossBasis(p.SourceKind) == "" || p.GrossBasis != grossBasis(p.SourceKind) || p.TaxTreatment != NoSupplierWithholding || !regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`).MatchString(p.Version) || len(p.TierRates) < 1 || len(p.TierRates) > 8 {
		return false
	}
	seen := map[string]bool{}
	for _, r := range p.TierRates {
		if !tierValid(r.Tier) || seen[r.Tier] || r.CommissionBasisPoints < 0 || r.CommissionBasisPoints > 10000 || (r.WalletRedemptionBasisPoints != nil && !financial.ValidRedemptionTerms(r.Tier, *r.WalletRedemptionBasisPoints)) {
			return false
		}
		seen[r.Tier] = true
	}
	return true
}
func policyLock(ctx context.Context, tx pgx.Tx, tenant, country, kind string, write bool) error {
	fn := "pg_advisory_xact_lock_shared"
	if write {
		fn = "pg_advisory_xact_lock"
	}
	_, err := tx.Exec(ctx, `SELECT `+fn+`(hashtextextended($1,0))`, "supplier-policy:"+tenant+":"+country+":"+kind)
	return err
}

// Apply records a separately requested and approved policy revision. Versions
// remain immutable after publication; activation moves only the scoped head.
func (s *Service) Apply(ctx context.Context, a Authorization, action, target string, raw []byte) error {
	a.Reason = strings.TrimSpace(a.Reason)
	if ctx == nil || !id(a.TenantID) || countryCurrency(a.Country) == "" || !id(a.RequestedBy) || !id(a.ApprovedBy) || a.RequestedBy == a.ApprovedBy || utf8.RuneCountInString(a.Reason) < 8 || utf8.RuneCountInString(a.Reason) > 500 || !regexp.MustCompile(`^[A-Za-z0-9._:-]{8,160}$`).MatchString(a.ChangeID) {
		return ErrForbidden
	}
	var in PolicyInput
	if action != PublishPolicy || !id(target) || !decode(raw, &in) || !validPolicy(in, a.Country) {
		return ErrInvalid
	}
	sort.Slice(in.TierRates, func(i, j int) bool { return in.TierRates[i].Tier < in.TierRates[j].Tier })
	fp := hash(struct {
		Auth           Authorization
		Action, Target string
		Input          PolicyInput
	}{a, action, target, in})
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "supplier-policy-command:"+a.ChangeID); err != nil {
		return err
	}
	if err = policyLock(ctx, tx, a.TenantID, a.Country, in.SourceKind, true); err != nil {
		return err
	}
	var previous string
	err = tx.QueryRow(ctx, `SELECT fingerprint FROM configuration.supplier_settlement_commands WHERE change_id=$1`, a.ChangeID).Scan(&previous)
	if err == nil {
		if previous != fp {
			return ErrConflict
		}
		return nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	var revision int64
	err = tx.QueryRow(ctx, `SELECT revision FROM configuration.supplier_settlement_heads WHERE tenant_id=$1 AND country=$2 AND source_kind=$3`, a.TenantID, a.Country, in.SourceKind).Scan(&revision)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if revision != in.ExpectedRevision {
		return ErrConflict
	}
	policy := Policy{ID: target, Revision: revision + 1, PolicyInput: in, PublishedAt: s.clock().UTC(), ChangeID: a.ChangeID}
	data, _ := json.Marshal(policy)
	_, err = tx.Exec(ctx, `INSERT INTO configuration.supplier_settlement_commands(change_id,tenant_id,country,requested_by,approved_by,reason,fingerprint,policy_id,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, a.ChangeID, a.TenantID, a.Country, a.RequestedBy, a.ApprovedBy, a.Reason, fp, target, policy.PublishedAt)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO configuration.supplier_settlement_policies(id,tenant_id,country,source_kind,currency,version,revision,change_id,snapshot,published_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, target, a.TenantID, a.Country, in.SourceKind, in.Currency, in.Version, policy.Revision, a.ChangeID, data, policy.PublishedAt)
	if err != nil {
		var pg *pgconn.PgError
		if errors.As(err, &pg) && pg.Code == "23505" {
			return ErrConflict
		}
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO configuration.supplier_settlement_heads(tenant_id,country,source_kind,revision,policy_id,active) VALUES($1,$2,$3,$4,$5,$6) ON CONFLICT(tenant_id,country,source_kind) DO UPDATE SET revision=EXCLUDED.revision,policy_id=EXCLUDED.policy_id,active=EXCLUDED.active`, a.TenantID, a.Country, in.SourceKind, policy.Revision, target, in.Active)
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Service) Workspace(ctx context.Context, tenant, country string) (Workspace, error) {
	if ctx == nil || !id(tenant) || countryCurrency(country) == "" {
		return Workspace{}, ErrInvalid
	}
	v := Workspace{Country: country, Policies: []Policy{}, UnavailableSources: []string{}, SnapshotAt: s.clock().UTC()}
	rows, err := s.pool.Query(ctx, `SELECT p.snapshot,h.active FROM configuration.supplier_settlement_heads h JOIN configuration.supplier_settlement_policies p ON p.id=h.policy_id AND p.tenant_id=h.tenant_id AND p.country=h.country AND p.source_kind=h.source_kind WHERE h.tenant_id=$1 AND h.country=$2 ORDER BY h.source_kind`, tenant, country)
	if err != nil {
		return v, err
	}
	defer rows.Close()
	configured := map[string]bool{}
	for rows.Next() {
		var raw []byte
		var active bool
		if err = rows.Scan(&raw, &active); err != nil {
			return v, err
		}
		var p Policy
		if json.Unmarshal(raw, &p) != nil {
			return v, ErrUnavailable
		}
		p.Active = active
		v.Policies = append(v.Policies, p)
		configured[p.SourceKind] = active
	}
	if err = rows.Err(); err != nil {
		return v, err
	}
	for _, kind := range []string{"FOOD", "BOOKING"} {
		if !configured[kind] {
			v.UnavailableSources = append(v.UnavailableSources, kind)
		}
	}
	return v, nil
}
