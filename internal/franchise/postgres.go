package franchise

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/financial"
)

type Service struct {
	pool            *pgxpool.Pool
	clock           func() time.Time
	retainedReturns atomic.Bool
}

func NewService(pool *pgxpool.Pool, clock func() time.Time) (*Service, error) {
	if pool == nil || clock == nil {
		return nil, ErrInvalid
	}
	return &Service{pool: pool, clock: clock}, nil
}
func (s *Service) Ready(ctx context.Context) error {
	var ok bool
	err := s.pool.QueryRow(ctx, `SELECT to_regclass('food.franchise_cash_tenders') IS NOT NULL AND to_regclass('booking.franchise_cash_tenders') IS NOT NULL AND to_regclass('ordering.franchise_cash_tenders') IS NOT NULL AND to_regclass('wallet.cash_debit_receipts') IS NOT NULL AND to_regclass('wallet.cash_finance_accounts') IS NOT NULL AND to_regclass('wallet.cash_funding_requirements') IS NOT NULL AND to_regclass('payment.cash_wallet_funding_facts') IS NOT NULL AND to_regclass('payment.hosted_initialization_authority') IS NOT NULL AND to_regclass('fulfillment.franchise_commands') IS NOT NULL AND to_regclass('ordering.franchise_revenue_sources') IS NOT NULL
 AND to_regclass('food.franchise_revenue_sources') IS NOT NULL AND to_regclass('booking.franchise_revenue_sources') IS NOT NULL
 AND to_regclass('booking.franchise_final_balance_receipts') IS NOT NULL AND to_regclass('payment.franchise_payment_receipts') IS NOT NULL
 AND to_regclass('wallet.franchise_debit_receipts') IS NOT NULL AND to_regclass('identity.franchise_license_holders') IS NOT NULL
 AND (SELECT count(*)=2 FROM information_schema.columns WHERE table_schema='fulfillment' AND table_name='franchise_centers' AND column_name IN ('revision','updated_at'))
 AND to_regclass('fulfillment.franchise_cost_history') IS NOT NULL
 AND EXISTS(SELECT 1 FROM information_schema.columns WHERE table_schema='fulfillment' AND table_name='franchise_costs' AND column_name='source_kind')`).Scan(&ok)
	if err != nil {
		return err
	}
	if !ok {
		return ErrIncomplete
	}
	// Plan the real owner-projection read under the configured runtime role. A
	// relation name alone cannot establish that its consumer has the required
	// columns and SELECT grants in a paired source deployment.
	query, err := franchiseRevenueSourcesSQL(ctx, s.pool)
	if err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx, query+`SELECT 1 FROM sources LIMIT 0`, "00000000-0000-4000-8000-000000000001", "IN")
	return err
}
func validScope(tenant, country string) bool {
	return validID(tenant) && regexp.MustCompile(`^[A-Z]{2}$`).MatchString(country)
}
func validID(v string) bool {
	_, err := uuid.Parse(v)
	return err == nil && v != "00000000-0000-0000-0000-000000000000"
}
func decode(raw []byte, out any) bool {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	return len(raw) <= 65536 && d.Decode(out) == nil && d.Decode(new(any)) == io.EOF
}
func reference(v string) bool { return regexp.MustCompile(`^[A-Za-z0-9._:-]{8,160}$`).MatchString(v) }

// Apply is called only by the governed admin executor after independent, fresh
// MFA approval. The complete domain mutation and replay receipt commit together.
func (s *Service) Apply(ctx context.Context, a Authorization, action, target string, payload []byte) error {
	return s.apply(ctx, a, action, target, payload, nil)
}

// RetainedMutationGuard consumes the caller's held financial transaction. The
// runtime uses it to serialize current policy and MFA with retained authority.
type RetainedMutationGuard func(context.Context, pgx.Tx) error

func (s *Service) ApplyRetainedGuarded(ctx context.Context, a Authorization, action, target string, payload []byte, guard RetainedMutationGuard) error {
	if guard == nil || action != ApproveRetainedCosts && action != RevokeRetainedCosts {
		return ErrForbidden
	}
	return s.apply(ctx, a, action, target, payload, guard)
}

func (s *Service) apply(ctx context.Context, a Authorization, action, target string, payload []byte, guard RetainedMutationGuard) error {
	if !validScope(a.TenantID, a.Country) || !reference(a.ChangeID) || !validID(a.RequestedBy) || !validID(a.ApprovedBy) || a.RequestedBy == a.ApprovedBy || len(strings.TrimSpace(a.Reason)) < 8 {
		return ErrForbidden
	}
	if len(payload) > 65536 {
		return ErrInvalid
	}
	raw, err := json.Marshal(struct {
		Action      string
		Target      string
		Payload     json.RawMessage
		RequestedBy string
		ApprovedBy  string
		Reason      string
	}{action, target, payload, a.RequestedBy, a.ApprovedBy, a.Reason})
	if err != nil {
		return ErrInvalid
	}
	h := sha256.Sum256(raw)
	fingerprint := hex.EncodeToString(h[:])
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "franchise:"+a.TenantID+":"+a.Country); err != nil {
		return err
	}
	var previous, tenant, country string
	err = tx.QueryRow(ctx, `SELECT fingerprint,tenant_id::text,country FROM fulfillment.franchise_commands WHERE change_id=$1`, a.ChangeID).Scan(&previous, &tenant, &country)
	if err == nil {
		if previous != fingerprint || tenant != a.TenantID || country != a.Country {
			return ErrConflict
		}
		return nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if guard != nil {
		if err = guard(ctx, tx); err != nil {
			return err
		}
	}
	now := s.clock().UTC()
	switch action {
	case PublishRules:
		var v struct {
			Version string `json:"version"`
		}
		if !decode(payload, &v) || v.Version != financial.Version || target != v.Version {
			return ErrInvalid
		}
		policy, _ := json.Marshal(map[string]any{"version": v.Version, "micro_basis_points": 800, "mini_basis_points": 900, "master_basis_points": 700, "charge_rounding": "HALF_UP", "pool_rounding": "FLOOR", "holder_remainder": "SORTED_ID", "loss_distribution": "ZERO", "missing_holders": "UNALLOCATED_LIABILITY", "commission_base": "MRP_BEFORE_DISCOUNT", "supplier_vector_minor": 10652})
		_, err = tx.Exec(ctx, `INSERT INTO fulfillment.franchise_rules VALUES($1,$2,$3,$4,$5) ON CONFLICT DO NOTHING`, a.TenantID, a.Country, v.Version, policy, now)
	case CreateCenter:
		err = s.createCenter(ctx, tx, a, target, payload, now)
	case UpdateRadius:
		err = s.updateRadius(ctx, tx, a, target, payload, now)
	case GrantLicense:
		err = s.grantLicense(ctx, tx, a, target, payload, now)
	case RevokeLicense:
		var v struct {
			LicenseID string `json:"license_id"`
		}
		if !decode(payload, &v) || !validID(v.LicenseID) || v.LicenseID != target {
			return ErrInvalid
		}
		result, e := tx.Exec(ctx, `UPDATE fulfillment.franchise_licenses SET valid_until=$4 WHERE tenant_id=$1 AND country=$2 AND id=$3 AND valid_until IS NULL`, a.TenantID, a.Country, v.LicenseID, now)
		err = e
		if e == nil && result.RowsAffected() != 1 {
			err = ErrConflict
		}
	case RecordProfit:
		err = s.recordProfit(ctx, tx, a, target, payload, now)
	case AmendProfit:
		err = s.amendProfit(ctx, tx, a, target, payload, now)
	case ApproveRetainedCosts:
		if !s.retainedReturns.Load() {
			return ErrIncomplete
		}
		err = s.approveRetainedCosts(ctx, tx, a, target, payload, now, guard)
	case RevokeRetainedCosts:
		err = s.revokeRetainedCosts(ctx, tx, a, target, payload, now, guard)
	case PostDistribution:
		err = s.post(ctx, tx, a, target, payload, now)
	case ReverseDistribution:
		err = s.reverse(ctx, tx, a, target, payload, now)
	default:
		return ErrInvalid
	}
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO fulfillment.franchise_commands(change_id,tenant_id,country,fingerprint,requested_by,approved_by,action,target_id,reason,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, a.ChangeID, a.TenantID, a.Country, fingerprint, a.RequestedBy, a.ApprovedBy, action, target, a.Reason, now)
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}
func (s *Service) createCenter(ctx context.Context, tx pgx.Tx, a Authorization, target string, raw []byte, now time.Time) error {
	var c Center
	if !decode(raw, &c) || !validID(c.ID) || target != c.ID || len(strings.TrimSpace(c.Name)) < 2 || len(c.Name) > 160 || len(c.PostalCodes) == 0 || len(c.PostalCodes) > 500 {
		return ErrInvalid
	}
	defaults := map[string]int64{"MICRO": 5000, "MINI": 20000, "MASTER": 200000}
	if defaults[c.Tier] == 0 {
		return ErrInvalid
	}
	if c.RadiusMeters == 0 {
		c.RadiusMeters = defaults[c.Tier]
	}
	if c.RadiusMeters < 100 || c.RadiusMeters > 1000000 {
		return ErrInvalid
	}
	sort.Strings(c.PostalCodes)
	for i, p := range c.PostalCodes {
		if !regexp.MustCompile(`^[0-9]{4,10}$`).MatchString(p) || i > 0 && p == c.PostalCodes[i-1] {
			return ErrInvalid
		}
	}
	var parent any
	if c.Tier == "MASTER" {
		if c.ParentID != "" {
			return ErrInvalid
		}
	} else {
		if !validID(c.ParentID) {
			return ErrInvalid
		}
		var tier string
		var codes []string
		var radius int64
		if err := tx.QueryRow(ctx, `SELECT tier,postal_codes,radius_meters FROM fulfillment.franchise_centers WHERE tenant_id=$1 AND country=$2 AND id=$3`, a.TenantID, a.Country, c.ParentID).Scan(&tier, &codes, &radius); err != nil {
			return ErrConflict
		}
		expected, maximum := "MASTER", 10
		if c.Tier == "MICRO" {
			expected, maximum = "MINI", 4
		}
		if tier != expected || c.RadiusMeters > radius {
			return ErrInvalid
		}
		for _, code := range c.PostalCodes {
			found := false
			for _, p := range codes {
				if p == code {
					found = true
				}
			}
			if !found {
				return ErrInvalid
			}
		}
		var count int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM fulfillment.franchise_centers WHERE tenant_id=$1 AND country=$2 AND parent_id=$3`, a.TenantID, a.Country, c.ParentID).Scan(&count); err != nil {
			return err
		}
		if count >= maximum {
			return ErrConflict
		}
		parent = c.ParentID
	}
	if c.Tier == "MICRO" {
		var overlap bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM fulfillment.franchise_centers WHERE tenant_id=$1 AND country=$2 AND tier='MICRO' AND postal_codes && $3::text[])`, a.TenantID, a.Country, c.PostalCodes).Scan(&overlap); err != nil {
			return err
		}
		if overlap {
			return ErrConflict
		}
	}
	_, err := tx.Exec(ctx, `INSERT INTO fulfillment.franchise_centers(id,tenant_id,country,tier,parent_id,name,postal_codes,radius_meters,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, c.ID, a.TenantID, a.Country, c.Tier, parent, c.Name, c.PostalCodes, c.RadiusMeters, now)
	return err
}
func (s *Service) grantLicense(ctx context.Context, tx pgx.Tx, a Authorization, target string, raw []byte, now time.Time) error {
	var l License
	if !decode(raw, &l) || !validID(l.ID) || target != l.ID || !validID(l.CenterID) || !validID(l.HolderID) || !reference(l.VerificationReference) || l.ValidFrom.IsZero() || l.ValidFrom.After(now) || l.ValidUntil != nil && (!l.ValidUntil.After(l.ValidFrom) || !l.ValidUntil.After(now)) {
		return ErrInvalid
	}
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM fulfillment.franchise_centers WHERE tenant_id=$1 AND country=$2 AND id=$3)`, a.TenantID, a.Country, l.CenterID).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return ErrConflict
	}
	if err := tx.QueryRow(ctx, `SELECT identity.participant_is_operational($1,$2,$3)`, a.TenantID, a.Country, l.HolderID).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return ErrConflict
	}
	_, err := tx.Exec(ctx, `INSERT INTO fulfillment.franchise_licenses(id,tenant_id,country,center_id,holder_id,valid_from,valid_until,verification_reference,approved_by,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, l.ID, a.TenantID, a.Country, l.CenterID, l.HolderID, l.ValidFrom, l.ValidUntil, l.VerificationReference, a.ApprovedBy, now)
	return err
}
func (s *Service) recordProfit(ctx context.Context, tx pgx.Tx, a Authorization, target string, raw []byte, now time.Time) error {
	var r ProfitRecord
	if !decode(raw, &r) || !normalizeRecord(&r) || target != r.SourceID || !validID(r.MicroCenterID) || !reference(r.EvidenceReference) {
		return ErrInvalid
	}
	fact, err := source(ctx, tx, a, r.source())
	recognized := fact.CompletedAt
	if err != nil {
		return err
	}
	if recognized.After(now) {
		return ErrIncomplete
	}
	if _, err = financial.NetProfit(r.Costs.Input(fact.RevenueMinor)); err != nil {
		return ErrInvalid
	}
	var eligible bool
	err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM fulfillment.franchise_centers WHERE tenant_id=$1 AND country=$2 AND id=$3 AND tier='MICRO' AND $4=ANY(postal_codes))`, a.TenantID, a.Country, r.MicroCenterID, fact.PostalCode).Scan(&eligible)
	if err != nil {
		return err
	}
	if !eligible {
		return ErrConflict
	}
	costs, _ := json.Marshal(r.Costs)
	_, err = tx.Exec(ctx, `INSERT INTO fulfillment.franchise_costs(tenant_id,country,source_kind,order_id,micro_center_id,recognized_at,currency,revenue_minor,costs,evidence_reference,source_snapshot,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`, a.TenantID, a.Country, r.SourceKind, r.SourceID, r.MicroCenterID, recognized, fact.Currency, fact.RevenueMinor, costs, r.EvidenceReference, fact.Authority, now)
	return err
}
func (s *Service) post(ctx context.Context, tx pgx.Tx, a Authorization, target string, raw []byte, now time.Time) error {
	var period Period
	if !decode(raw, &period) || !validID(target) || period.PolicyVersion != financial.Version || period.StartsAt.IsZero() || !period.EndsAt.After(period.StartsAt) || period.EndsAt.After(now) || period.EndsAt.Sub(period.StartsAt) > 366*24*time.Hour {
		return ErrInvalid
	}
	var published, overlap bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM fulfillment.franchise_rules WHERE tenant_id=$1 AND country=$2 AND version=$3),EXISTS(SELECT 1 FROM fulfillment.franchise_batches WHERE tenant_id=$1 AND country=$2 AND state='POSTED' AND starts_at<$5 AND ends_at>$4)`, a.TenantID, a.Country, period.PolicyVersion, period.StartsAt, period.EndsAt).Scan(&published, &overlap); err != nil {
		return err
	}
	if !published || overlap {
		return ErrConflict
	}
	currency := map[string]string{"IN": "INR", "NG": "NGN"}[a.Country]
	if currency == "" {
		return ErrInvalid
	}
	facts, err := loadPeriod(ctx, tx, a, period, currency)
	if err != nil {
		return err
	}
	ids, nets, tiers := facts.IDs, facts.Nets, facts.Tiers
	statement := Statement{ID: target, State: "POSTED", Period: period, SourceOrderIDs: ids, SourceOrderCount: len(ids), SourceCount: len(facts.Sources), SourceReferences: facts.Sources, Pools: []CenterPool{}, Currency: currency, NetProfitMinor: facts.Net}
	centers := []string{}
	for id := range nets {
		centers = append(centers, id)
	}
	sort.Strings(centers)
	statement.PlatformRetainedMinor = statement.NetProfitMinor
	for _, center := range centers {
		holders := facts.Holders[center]
		d, e := financial.Distribute(nets[center], map[string][]string{tiers[center]: holders})
		if e != nil {
			return e
		}
		for _, pool := range d.Pools {
			if pool.Tier == tiers[center] {
				statement.Pools = append(statement.Pools, CenterPool{center, nets[center], pool})
				statement.PlatformRetainedMinor, e = signedAdd(statement.PlatformRetainedMinor, -pool.AmountMinor)
				if e != nil {
					return e
				}
			}
		}
	}
	encoded, _ := json.Marshal(statement)
	if facts.HasRetained {
		encoded = encodeRetainedStatement(statement, "")
	}
	if _, err = tx.Exec(ctx, `INSERT INTO fulfillment.franchise_batches(id,tenant_id,country,starts_at,ends_at,policy_version,currency,state,snapshot,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,'POSTED',$8,$9)`, target, a.TenantID, a.Country, period.StartsAt, period.EndsAt, period.PolicyVersion, statement.Currency, encoded, now); err != nil {
		return err
	}
	sourceKinds, sourceIDs := make([]string, len(facts.Sources)), make([]string, len(facts.Sources))
	for i, ref := range facts.Sources {
		sourceKinds[i], sourceIDs[i] = ref.SourceKind, ref.SourceID
	}
	if _, err = tx.Exec(ctx, `INSERT INTO fulfillment.franchise_source_claims(tenant_id,country,source_kind,order_id,batch_id) SELECT $1,$2,x.kind,x.id,$5 FROM unnest($3::text[],$4::uuid[]) x(kind,id)`, a.TenantID, a.Country, sourceKinds, sourceIDs, target); err != nil {
		return err
	}
	entries := [][]any{}
	for _, pool := range statement.Pools {
		for _, share := range pool.Pool.Shares {
			entries = append(entries, []any{uuid.NewString(), a.TenantID, a.Country, target, pool.CenterID, share.HolderID, share.AmountMinor, statement.Currency, "ACCRUAL", now})
		}
	}
	if len(entries) > 100000 {
		return ErrInvalid
	}
	if len(entries) > 0 {
		if _, err = tx.CopyFrom(ctx, pgx.Identifier{"fulfillment", "franchise_profit_entries"}, []string{"id", "tenant_id", "country", "batch_id", "center_id", "holder_id", "amount_minor", "currency", "kind", "created_at"}, pgx.CopyFromRows(entries)); err != nil {
			return err
		}
	}

	return nil
}
func signedAdd(a, b int64) (int64, error) {
	if b > 0 && a > math.MaxInt64-b || b < 0 && a < math.MinInt64-b {
		return 0, ErrInvalid
	}
	result := a + b
	if result > 9007199254740991 || result < -9007199254740991 {
		return 0, ErrInvalid
	}
	return result, nil
}
func (s *Service) reverse(ctx context.Context, tx pgx.Tx, a Authorization, target string, raw []byte, now time.Time) error {
	var v struct {
		BatchID string `json:"batch_id"`
	}
	if !decode(raw, &v) || v.BatchID != target || !validID(target) {
		return ErrInvalid
	}
	result, err := tx.Exec(ctx, `UPDATE fulfillment.franchise_batches SET state='REVERSED',reversed_at=$4 WHERE tenant_id=$1 AND country=$2 AND id=$3 AND state='POSTED'`, a.TenantID, a.Country, target, now)
	if err != nil {
		return err
	}
	if result.RowsAffected() != 1 {
		return ErrConflict
	}
	_, err = tx.Exec(ctx, `INSERT INTO fulfillment.franchise_profit_entries(id,tenant_id,country,batch_id,center_id,holder_id,amount_minor,currency,kind,reverses_id,created_at) SELECT gen_random_uuid(),tenant_id,country,batch_id,center_id,holder_id,-amount_minor,currency,'REVERSAL',id,$4 FROM fulfillment.franchise_profit_entries WHERE tenant_id=$1 AND country=$2 AND batch_id=$3 AND kind='ACCRUAL'`, a.TenantID, a.Country, target, now)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `DELETE FROM fulfillment.franchise_source_claims WHERE tenant_id=$1 AND country=$2 AND batch_id=$3`, a.TenantID, a.Country, target)
	return err
}
func (s *Service) Workspace(ctx context.Context, tenant, country string) (Workspace, error) {
	w := Workspace{Centers: []Center{}, Licenses: []License{}, Costs: []CostRecord{}, Statements: []Statement{}, Entries: []Entry{}, PolicyVersion: financial.Version}
	if !validScope(tenant, country) {
		return w, ErrForbidden
	}
	rows, err := s.pool.Query(ctx, `SELECT id::text,tier,COALESCE(parent_id::text,''),name,postal_codes,radius_meters,revision FROM fulfillment.franchise_centers WHERE tenant_id=$1 AND country=$2 ORDER BY tier,name,id LIMIT 1000`, tenant, country)
	if err != nil {
		return w, err
	}
	for rows.Next() {
		var c Center
		if err = rows.Scan(&c.ID, &c.Tier, &c.ParentID, &c.Name, &c.PostalCodes, &c.RadiusMeters, &c.Revision); err != nil {
			rows.Close()
			return w, err
		}
		w.Centers = append(w.Centers, c)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return w, err
	}
	rows, err = s.pool.Query(ctx, `SELECT b.snapshot - 'source_order_ids' - 'source_references',b.state,
 jsonb_array_length(b.snapshot->'source_order_ids'),COALESCE((b.snapshot->>'source_count')::integer,jsonb_array_length(b.snapshot->'source_order_ids'))
 FROM fulfillment.franchise_batches b WHERE b.tenant_id=$1 AND b.country=$2 ORDER BY b.created_at DESC,b.id LIMIT 100`, tenant, country)
	if err != nil {
		return w, err
	}
	for rows.Next() {
		var raw []byte
		var state string
		var sourceCount int
		var catalogCount int
		if err = rows.Scan(&raw, &state, &catalogCount, &sourceCount); err != nil {
			rows.Close()
			return w, err
		}
		var st Statement
		if json.Unmarshal(raw, &st) != nil {
			rows.Close()
			return w, fmt.Errorf("invalid franchise snapshot")
		}
		st.State = state
		st.SourceOrderIDs = []string{}
		st.SourceOrderCount = catalogCount
		st.SourceCount = sourceCount
		st.SourceReferences = []SourceReference{}
		w.Statements = append(w.Statements, st)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return w, err
	}
	statementIDs := make([]string, 0, len(w.Statements))
	for _, st := range w.Statements {
		if st.State == "POSTED" {
			statementIDs = append(statementIDs, st.ID)
		}
	}
	eligibility, e := batchEligibility(ctx, s.pool, tenant, country, statementIDs)
	if e != nil {
		return w, e
	}
	for i := range w.Statements {
		w.Statements[i].RequiresReconciliation = w.Statements[i].State == "POSTED" && !eligibility[w.Statements[i].ID]
	}
	rows, err = s.pool.Query(ctx, `SELECT id::text,batch_id::text,center_id::text,holder_id::text,amount_minor,currency,kind,created_at FROM fulfillment.franchise_profit_entries WHERE tenant_id=$1 AND country=$2 ORDER BY created_at DESC,id LIMIT 500`, tenant, country)
	if err != nil {
		return w, err
	}
	defer rows.Close()
	for rows.Next() {
		var e Entry
		if err = rows.Scan(&e.ID, &e.BatchID, &e.CenterID, &e.HolderID, &e.AmountMinor, &e.Currency, &e.Kind, &e.CreatedAt); err != nil {
			return w, err
		}
		w.Entries = append(w.Entries, e)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return w, err
	}
	err = s.workspaceInputs(ctx, tenant, country, &w)
	return w, err
}
