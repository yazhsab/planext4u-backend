package franchise

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/financial"
)

// EnableRetainedReturns is explicit paired activation; the default service has
// no new return-cost approvals or automatic replacement effects. Independently
// governed revocation remains available for previously accepted authorities.
func (s *Service) EnableRetainedReturns(ctx context.Context) error {
	if err := s.RetainedReturnsReady(ctx); err != nil {
		return err
	}
	s.retainedReturns.Store(true)
	return nil
}

func (s *Service) RetainedReturnsEnabled() bool { return s.retainedReturns.Load() }

// RetainedReturnsReady is separate from the released earnings authority. It
// plans real reads and verifies least-privilege capabilities without mutations.
func (s *Service) RetainedReturnsReady(ctx context.Context) error {
	if err := s.Ready(ctx); err != nil {
		return err
	}
	for _, relation := range []string{"ordering.retained_catalog_sources", "ordering.retained_return_sources", "commerce.settlement_purchase_authority", "payment.retained_payment_sources", "payment.retained_refund_receipts", "wallet.retained_point_receipts", "wallet.retained_cash_receipts", "fulfillment.franchise_retained_cost_authorities", "fulfillment.franchise_retained_cost_heads", "fulfillment.franchise_retained_jobs", "fulfillment.franchise_retained_replacements"} {
		if _, err := s.pool.Exec(ctx, "SELECT 1 FROM "+relation+" LIMIT 0"); err != nil {
			return err
		}
	}
	var ok bool
	err := s.pool.QueryRow(ctx, `SELECT has_table_privilege(current_user,'fulfillment.franchise_retained_cost_authorities','INSERT')
 AND has_table_privilege(current_user,'fulfillment.franchise_retained_cost_heads','INSERT') AND has_table_privilege(current_user,'fulfillment.franchise_retained_cost_heads','UPDATE')
 AND has_table_privilege(current_user,'fulfillment.franchise_retained_jobs','INSERT') AND has_table_privilege(current_user,'fulfillment.franchise_retained_jobs','UPDATE')
 AND has_table_privilege(current_user,'fulfillment.franchise_retained_replacements','INSERT')`).Scan(&ok)
	if err != nil {
		return err
	}
	if !ok {
		return ErrIncomplete
	}
	err = s.pool.QueryRow(ctx, `SELECT has_table_privilege(current_user,'fulfillment.franchise_cost_history','INSERT')
 AND has_table_privilege(current_user,'fulfillment.franchise_batches','INSERT') AND has_table_privilege(current_user,'fulfillment.franchise_batches','UPDATE')
 AND has_table_privilege(current_user,'fulfillment.franchise_profit_entries','INSERT')
 AND has_table_privilege(current_user,'fulfillment.franchise_source_claims','INSERT') AND has_table_privilege(current_user,'fulfillment.franchise_source_claims','DELETE')
 AND has_table_privilege(current_user,'fulfillment.franchise_commands','INSERT')
 AND (SELECT bool_and(has_column_privilege(current_user,'fulfillment.franchise_costs',col,'UPDATE')) FROM unnest(ARRAY['costs','evidence_reference','revenue_minor','currency','recognized_at','source_snapshot','revision','updated_at']) col)`).Scan(&ok)
	if err != nil {
		return err
	}
	if !ok {
		return ErrIncomplete
	}
	return nil
}

func retainedScopeLock(ctx context.Context, tx pgx.Tx, tenant, country string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "franchise:"+tenant+":"+country)
	return err
}

func (s *Service) PreviewRetainedReturn(ctx context.Context, tenant, country, id string) (RetainedReturnPreview, error) {
	v := RetainedReturnPreview{SourceID: id}
	if !validScope(tenant, country) || !validID(id) {
		return v, ErrInvalid
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return v, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err = retainedScopeLock(ctx, tx, tenant, country); err != nil {
		return v, err
	}
	p, revision, _, err := readRetainedProof(ctx, tx, tenant, country, id)
	if err != nil {
		return v, err
	}
	v.Currency, v.OriginalRevenueMinor, v.ReturnedMinor, v.RetainedRevenueMinor, v.ReturnCount, v.ReturnFingerprint, v.CostRevision = p.Currency, p.OriginalRevenue, p.ReturnedMinor, p.OriginalRevenue-p.ReturnedMinor, len(p.Returns), retainedDigest(p), revision
	err = tx.QueryRow(ctx, `SELECT revision,active FROM fulfillment.franchise_retained_cost_heads WHERE tenant_id=$1 AND country=$2 AND order_id=$3`, tenant, country, id).Scan(&v.AuthorityRevision, &v.AuthorityActive)
	if errors.Is(err, pgx.ErrNoRows) {
		err = nil
	}
	return v, err
}

func (s *Service) approveRetainedCosts(ctx context.Context, tx pgx.Tx, a Authorization, target string, raw []byte, now time.Time, guard RetainedMutationGuard) error {
	var v RetainedCostApproval
	if !decode(raw, &v) || v.SourceID != target || !validID(target) || v.ExpectedRevision < 0 || v.ExpectedCostRevision < 1 || !regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(v.ReturnFingerprint) || !reference(v.EvidenceReference) {
		return ErrInvalid
	}
	costs, ok := v.Costs.values()
	if !ok {
		return ErrInvalid
	}
	p, revision, micro, err := readRetainedProof(ctx, tx, a.TenantID, a.Country, target)
	if err != nil {
		return err
	}
	if p.CompletedAt.After(now) || revision != v.ExpectedCostRevision || retainedDigest(p) != v.ReturnFingerprint {
		return ErrConflict
	}
	if _, err = financial.NetProfit(costs.Input(p.OriginalRevenue - p.ReturnedMinor)); err != nil {
		return ErrInvalid
	}
	var headRevision int64
	err = tx.QueryRow(ctx, `SELECT revision FROM fulfillment.franchise_retained_cost_heads WHERE tenant_id=$1 AND country=$2 AND order_id=$3`, a.TenantID, a.Country, target).Scan(&headRevision)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if headRevision != v.ExpectedRevision {
		return ErrConflict
	}
	if guard != nil {
		if err = guard(ctx, tx); err != nil {
			return err
		}
	}
	id := uuid.NewString()
	encoded, _ := json.Marshal(costs)
	_, err = tx.Exec(ctx, `INSERT INTO fulfillment.franchise_retained_cost_authorities(id,tenant_id,country,order_id,revision,expected_cost_revision,return_fingerprint,original_authority,costs,evidence_reference,requested_by,approved_by,change_id,created_at,micro_center_id) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)`, id, a.TenantID, a.Country, target, headRevision+1, revision, v.ReturnFingerprint, p.OriginalAuthority, encoded, v.EvidenceReference, a.RequestedBy, a.ApprovedBy, a.ChangeID, now, micro)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO fulfillment.franchise_retained_cost_heads(tenant_id,country,order_id,revision,authority_id,active,updated_at) VALUES($1,$2,$3,$4,$5,true,$6) ON CONFLICT(tenant_id,country,order_id) DO UPDATE SET revision=EXCLUDED.revision,authority_id=EXCLUDED.authority_id,active=true,updated_at=EXCLUDED.updated_at`, a.TenantID, a.Country, target, headRevision+1, id, now)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE fulfillment.franchise_retained_jobs SET state='SUPERSEDED',lease_token=NULL,lease_until=NULL,last_error='AUTHORITY_SUPERSEDED' WHERE tenant_id=$1 AND country=$2 AND order_id=$3 AND state='PENDING'`, a.TenantID, a.Country, target)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO fulfillment.franchise_retained_jobs(authority_id,tenant_id,country,order_id,state,next_attempt_at,created_at) VALUES($1,$2,$3,$4,'PENDING',$5,$5)`, id, a.TenantID, a.Country, target, now)
	return err
}

func (s *Service) revokeRetainedCosts(ctx context.Context, tx pgx.Tx, a Authorization, target string, raw []byte, now time.Time, guard RetainedMutationGuard) error {
	var v RetainedCostRevocation
	if !decode(raw, &v) || v.SourceID != target || !validID(target) || v.ExpectedRevision < 1 {
		return ErrInvalid
	}
	if guard != nil {
		if err := guard(ctx, tx); err != nil {
			return err
		}
	}
	r, err := tx.Exec(ctx, `UPDATE fulfillment.franchise_retained_cost_heads SET active=false,revision=revision+1,updated_at=$5 WHERE tenant_id=$1 AND country=$2 AND order_id=$3 AND revision=$4 AND active`, a.TenantID, a.Country, target, v.ExpectedRevision, now)
	if err != nil {
		return err
	}
	if r.RowsAffected() != 1 {
		return ErrConflict
	}
	_, err = tx.Exec(ctx, `UPDATE fulfillment.franchise_retained_jobs SET state='SUPERSEDED',lease_token=NULL,lease_until=NULL,last_error='AUTHORITY_REVOKED' WHERE tenant_id=$1 AND country=$2 AND order_id=$3 AND state='PENDING'`, a.TenantID, a.Country, target)
	return err
}

func (s *Service) RetainedReturnJobs(ctx context.Context, tenant, country string) ([]RetainedReturnJob, error) {
	if !validScope(tenant, country) {
		return nil, ErrInvalid
	}
	rows, err := s.pool.Query(ctx, `SELECT authority_id::text,order_id::text,state,attempts,COALESCE(last_error,''),COALESCE(previous_batch_id::text,''),COALESCE(replacement_batch_id::text,''),applied_at FROM fulfillment.franchise_retained_jobs WHERE tenant_id=$1 AND country=$2 ORDER BY created_at DESC,authority_id LIMIT 100`, tenant, country)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []RetainedReturnJob{}
	for rows.Next() {
		var v RetainedReturnJob
		if err = rows.Scan(&v.AuthorityID, &v.SourceID, &v.State, &v.Attempts, &v.LastError, &v.PreviousBatchID, &v.ReplacementBatchID, &v.AppliedAt); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
