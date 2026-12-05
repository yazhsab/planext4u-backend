package qcommerce

import (
	"context"
	"encoding/json"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
)

const ReconcileStock = "RECONCILE_FACILITY_STOCK"
const UnallocatedShelf = "UNALLOCATED_SHELF"

type CycleCountLineInput struct {
	VariantID                string `json:"variant_id"`
	ExpectedRevision         int64  `json:"expected_revision"`
	CountedAvailableQuantity int64  `json:"counted_available_quantity"`
}
type CycleCountInput struct {
	Reference                string                `json:"reference"`
	EvidenceReference        string                `json:"evidence_reference"`
	ObservedAt               time.Time             `json:"observed_at"`
	CountScope               string                `json:"count_scope"`
	ExpectedFacilityRevision int64                 `json:"expected_facility_revision"`
	Lines                    []CycleCountLineInput `json:"lines"`
}
type CycleCountLine struct {
	VariantID        string `json:"variant_id"`
	ExpectedRevision int64  `json:"expected_revision"`
	ResultRevision   int64  `json:"result_revision"`
	PreviousQuantity int64  `json:"previous_quantity"`
	CountedQuantity  int64  `json:"counted_quantity"`
	Delta            int64  `json:"delta"`
	JournalID        int64  `json:"journal_id,omitempty"`
}
type CycleCountReceipt struct {
	ID                       int64            `json:"id"`
	ChangeID                 string           `json:"change_id"`
	FacilityID               string           `json:"facility_id"`
	Reference                string           `json:"reference"`
	EvidenceReference        string           `json:"evidence_reference"`
	CountScope               string           `json:"count_scope"`
	ExpectedFacilityRevision int64            `json:"expected_facility_revision"`
	ObservedAt               time.Time        `json:"observed_at"`
	CreatedAt                time.Time        `json:"created_at"`
	RequestedBy              string           `json:"requested_by"`
	ApprovedBy               string           `json:"approved_by"`
	Reason                   string           `json:"reason"`
	Lines                    []CycleCountLine `json:"lines"`
}
type CycleCountPage struct {
	Items      []CycleCountReceipt `json:"items"`
	NextCursor int64               `json:"next_cursor,omitempty"`
	HasMore    bool                `json:"has_more"`
}

func (s *Service) reconcileStock(ctx context.Context, tx pgx.Tx, a Authorization, target string, raw []byte, now time.Time) error {
	var in CycleCountInput
	if !decode(raw, &in) || !key(in.Reference) || !key(in.EvidenceReference) || in.CountScope != UnallocatedShelf || in.ExpectedFacilityRevision < 1 || in.ObservedAt.IsZero() || in.ObservedAt.After(now) || in.ObservedAt.Before(now.Add(-24*time.Hour)) || len(in.Lines) < 1 || len(in.Lines) > 100 {
		return ErrInvalid
	}
	f, e := facility(ctx, tx, a.TenantID, a.Country, target)
	if e != nil {
		return e
	}
	if f.Revision != in.ExpectedFacilityRevision {
		return ErrConflict
	}
	lines := append([]CycleCountLineInput{}, in.Lines...)
	sort.Slice(lines, func(i, j int) bool { return lines[i].VariantID < lines[j].VariantID })
	for i, l := range lines {
		if !id(l.VariantID) || l.ExpectedRevision < 1 || l.CountedAvailableQuantity < 0 || l.CountedAvailableQuantity > 2147483647 || i > 0 && l.VariantID == lines[i-1].VariantID {
			return ErrInvalid
		}
	}
	if _, e = tx.Exec(ctx, `INSERT INTO inventory.facility_cycle_counts(change_id,tenant_id,country,facility_id,reference,evidence_reference,count_scope,expected_facility_revision,observed_at,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, a.ChangeID, a.TenantID, a.Country, target, in.Reference, in.EvidenceReference, in.CountScope, in.ExpectedFacilityRevision, in.ObservedAt.UTC(), now); e != nil {
		return e
	}
	for _, l := range lines {
		// Validate book stock against its append-only journal before accepting
		// physical evidence. A count cannot silently legitimize a corrupt balance.
		available, e := stock(ctx, tx, a.TenantID, a.Country, target, l.VariantID, true)
		if e != nil {
			return e
		}
		var revision int64
		var updated time.Time
		if e = tx.QueryRow(ctx, `SELECT revision,updated_at FROM inventory.facility_stock WHERE tenant_id=$1 AND country=$2 AND facility_id=$3 AND variant_id=$4`, a.TenantID, a.Country, target, l.VariantID).Scan(&revision, &updated); e != nil {
			return e
		}
		if revision != l.ExpectedRevision || updated.After(in.ObservedAt) {
			return ErrConflict
		}
		delta := l.CountedAvailableQuantity - available
		r, e := tx.Exec(ctx, `UPDATE inventory.facility_stock SET available_quantity=available_quantity+$5,revision=revision+1,updated_at=$6 WHERE tenant_id=$1 AND country=$2 AND facility_id=$3 AND variant_id=$4 AND revision=$7`, a.TenantID, a.Country, target, l.VariantID, delta, now, revision)
		if e != nil {
			return e
		}
		if r.RowsAffected() != 1 {
			return ErrConflict
		}
		var journal any
		if delta != 0 {
			var journalID int64
			if e = tx.QueryRow(ctx, `INSERT INTO inventory.facility_stock_ledger(tenant_id,country,facility_id,variant_id,delta,kind,change_id,reference,created_at) VALUES($1,$2,$3,$4,$5,'COUNT_ADJUSTMENT',$6,$7,$8) RETURNING id`, a.TenantID, a.Country, target, l.VariantID, delta, a.ChangeID, in.Reference, now).Scan(&journalID); e != nil {
				return e
			}
			journal = journalID
		}
		if _, e = tx.Exec(ctx, `INSERT INTO inventory.facility_cycle_count_lines(change_id,tenant_id,country,facility_id,variant_id,expected_revision,result_revision,previous_quantity,counted_quantity,journal_id) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, a.ChangeID, a.TenantID, a.Country, target, l.VariantID, revision, revision+1, available, l.CountedAvailableQuantity, journal); e != nil {
			return e
		}
	}
	return nil
}
func (s *Service) CycleCounts(ctx context.Context, tenant, country, facilityID string, beforeID int64, limit int) (CycleCountPage, error) {
	p := CycleCountPage{Items: []CycleCountReceipt{}}
	if ctx == nil || !scope(tenant, country) || !id(facilityID) || beforeID < 0 || limit < 1 || limit > 100 {
		return p, ErrInvalid
	}
	rows, e := s.pool.Query(ctx, `SELECT c.id,c.change_id,c.facility_id::text,c.reference,c.evidence_reference,c.count_scope,c.expected_facility_revision,c.observed_at,c.created_at,a.requested_by::text,a.approved_by::text,a.reason,COALESCE((SELECT jsonb_agg(jsonb_build_object('variant_id',l.variant_id,'expected_revision',l.expected_revision,'result_revision',l.result_revision,'previous_quantity',l.previous_quantity,'counted_quantity',l.counted_quantity,'delta',l.delta,'journal_id',COALESCE(l.journal_id,0)) ORDER BY l.variant_id) FROM inventory.facility_cycle_count_lines l WHERE l.change_id=c.change_id),'[]'::jsonb) FROM inventory.facility_cycle_counts c JOIN inventory.facility_commands a ON a.change_id=c.change_id AND a.tenant_id=c.tenant_id AND a.country=c.country WHERE c.tenant_id=$1 AND c.country=$2 AND c.facility_id=$3 AND ($4=0 OR c.id<$4) ORDER BY c.id DESC LIMIT $5`, tenant, country, facilityID, beforeID, limit+1)
	if e != nil {
		return p, e
	}
	defer rows.Close()
	for rows.Next() {
		var v CycleCountReceipt
		var lines []byte
		if e = rows.Scan(&v.ID, &v.ChangeID, &v.FacilityID, &v.Reference, &v.EvidenceReference, &v.CountScope, &v.ExpectedFacilityRevision, &v.ObservedAt, &v.CreatedAt, &v.RequestedBy, &v.ApprovedBy, &v.Reason, &lines); e != nil {
			return p, e
		}
		if e = json.Unmarshal(lines, &v.Lines); e != nil {
			return p, e
		}
		p.Items = append(p.Items, v)
	}
	if e = rows.Err(); e != nil {
		return p, e
	}
	if len(p.Items) > limit {
		p.HasMore = true
		p.Items = p.Items[:limit]
		p.NextCursor = p.Items[len(p.Items)-1].ID
	}
	return p, nil
}
