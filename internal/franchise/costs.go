package franchise

import (
	"context"
	"encoding/json"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/financial"
)

// A correction retains the previous cost record and the independently approved
// command in one transaction. Closed source claims must be reversed first.
func (s *Service) amendProfit(ctx context.Context, tx pgx.Tx, a Authorization, target string, raw []byte, now time.Time) error {
	var v CostAmendment
	if !decode(raw, &v) || !normalizeRecord(&v.ProfitRecord) || target != v.SourceID || !validID(v.MicroCenterID) || v.ExpectedRevision < 1 || !reference(v.EvidenceReference) {
		return ErrInvalid
	}
	fact, err := source(ctx, tx, a, v.source())
	completed := fact.CompletedAt
	if err != nil {
		return err
	}
	if completed.After(now) {
		return ErrIncomplete
	}
	if _, err = financial.NetProfit(v.Costs.Input(fact.RevenueMinor)); err != nil {
		return ErrInvalid
	}
	var eligible bool
	err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM fulfillment.franchise_centers
 WHERE tenant_id=$1 AND country=$2 AND id=$3 AND tier='MICRO' AND $4=ANY(postal_codes))
 AND NOT EXISTS(SELECT 1 FROM fulfillment.franchise_source_claims WHERE tenant_id=$1 AND country=$2 AND source_kind=$6 AND order_id=$5)`, a.TenantID, a.Country, v.MicroCenterID, fact.PostalCode, target, v.SourceKind).Scan(&eligible)
	if err != nil {
		return err
	}
	if !eligible {
		return ErrConflict
	}
	if _, err = tx.Exec(ctx, `SELECT set_config('p4u.franchise_source_kind',$1,true)`, v.SourceKind); err != nil {
		return err
	}
	result, err := tx.Exec(ctx, `INSERT INTO fulfillment.franchise_cost_history(tenant_id,country,source_kind,order_id,revision,micro_center_id,costs,evidence_reference,revenue_minor,currency,recognized_at,source_snapshot,superseded_at,change_id)
 SELECT tenant_id,country,source_kind,order_id,revision,micro_center_id,costs,evidence_reference,revenue_minor,currency,recognized_at,source_snapshot,$5,$6 FROM fulfillment.franchise_costs
 WHERE tenant_id=$1 AND country=$2 AND order_id=$3 AND revision=$4 AND source_kind=$7`, a.TenantID, a.Country, target, v.ExpectedRevision, now, a.ChangeID, v.SourceKind)
	if err != nil {
		return err
	}
	if result.RowsAffected() != 1 {
		return ErrConflict
	}
	costs, _ := json.Marshal(v.Costs)
	result, err = tx.Exec(ctx, `UPDATE fulfillment.franchise_costs SET micro_center_id=$4,costs=$5,evidence_reference=$6,revision=revision+1,updated_at=$7,
 revenue_minor=$10,currency=$11,recognized_at=$12,source_snapshot=$13
 WHERE tenant_id=$1 AND country=$2 AND order_id=$3 AND revision=$8 AND source_kind=$9`, a.TenantID, a.Country, target, v.MicroCenterID, costs, v.EvidenceReference, now, v.ExpectedRevision, v.SourceKind, fact.RevenueMinor, fact.Currency, completed, fact.Authority)
	if err != nil {
		return err
	}
	if result.RowsAffected() != 1 {
		return ErrConflict
	}
	return nil
}

func (s *Service) workspaceInputs(ctx context.Context, tenant, country string, w *Workspace) error {
	rows, err := s.pool.Query(ctx, `SELECT id::text,center_id::text,holder_id::text,valid_from,valid_until,verification_reference
 FROM fulfillment.franchise_licenses WHERE tenant_id=$1 AND country=$2 ORDER BY created_at DESC,id LIMIT 1000`, tenant, country)
	if err != nil {
		return err
	}
	for rows.Next() {
		var license License
		if err = rows.Scan(&license.ID, &license.CenterID, &license.HolderID, &license.ValidFrom, &license.ValidUntil, &license.VerificationReference); err != nil {
			rows.Close()
			return err
		}
		w.Licenses = append(w.Licenses, license)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	rows, err = s.pool.Query(ctx, `SELECT source_kind,order_id::text,micro_center_id::text,costs,evidence_reference,revision,revenue_minor,currency,recognized_at
 FROM fulfillment.franchise_costs WHERE tenant_id=$1 AND country=$2 ORDER BY updated_at DESC,source_kind,order_id LIMIT 100`, tenant, country)
	if err != nil {
		return err
	}
	for rows.Next() {
		var record CostRecord
		var raw []byte
		if err = rows.Scan(&record.SourceKind, &record.SourceID, &record.MicroCenterID, &raw, &record.EvidenceReference, &record.Revision, &record.RevenueMinor, &record.Currency, &record.RecognizedAt); err != nil {
			rows.Close()
			return err
		}
		if err = json.Unmarshal(raw, &record.Costs); err != nil {
			rows.Close()
			return err
		}
		if record.SourceKind == SourceCatalog {
			record.OrderID = record.SourceID
		}
		w.Costs = append(w.Costs, record)
	}
	err = rows.Err()
	rows.Close()
	return err
}
