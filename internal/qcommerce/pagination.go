package qcommerce

import (
	"context"
	"encoding/json"
	"time"
)

type FacilityPage struct {
	Items      []Facility `json:"items"`
	NextCursor string     `json:"next_cursor,omitempty"`
	HasMore    bool       `json:"has_more"`
}
type StockPage struct {
	Items      []Stock `json:"items"`
	NextCursor string  `json:"next_cursor,omitempty"`
	HasMore    bool    `json:"has_more"`
}
type StockLedgerEntry struct {
	ID            int64     `json:"id"`
	FacilityID    string    `json:"facility_id"`
	VariantID     string    `json:"variant_id"`
	Delta         int64     `json:"delta"`
	Kind          string    `json:"kind"`
	ChangeID      string    `json:"change_id,omitempty"`
	ReservationID string    `json:"reservation_id,omitempty"`
	Reference     string    `json:"reference"`
	CreatedAt     time.Time `json:"created_at"`
}
type StockLedgerPage struct {
	Items      []StockLedgerEntry `json:"items"`
	NextCursor int64              `json:"next_cursor,omitempty"`
	HasMore    bool               `json:"has_more"`
}

func (s *Service) Facilities(ctx context.Context, tenant, country, afterID string, limit int) (FacilityPage, error) {
	p := FacilityPage{Items: []Facility{}}
	if ctx == nil || !scope(tenant, country) || afterID != "" && !id(afterID) || limit < 1 || limit > 500 {
		return p, ErrInvalid
	}
	rows, e := s.pool.Query(ctx, `SELECT snapshot FROM inventory.facilities WHERE tenant_id=$1 AND country=$2 AND ($3='' OR id::text>$3) ORDER BY id LIMIT $4`, tenant, country, afterID, limit+1)
	if e != nil {
		return p, e
	}
	defer rows.Close()
	for rows.Next() {
		var raw []byte
		var f Facility
		if e = rows.Scan(&raw); e == nil {
			e = json.Unmarshal(raw, &f)
		}
		if e != nil {
			return p, e
		}
		p.Items = append(p.Items, f)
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
func (s *Service) FacilityStock(ctx context.Context, tenant, country, facilityID, afterVariantID string, limit int) (StockPage, error) {
	p := StockPage{Items: []Stock{}}
	if ctx == nil || !scope(tenant, country) || !id(facilityID) || afterVariantID != "" && !id(afterVariantID) || limit < 1 || limit > 1000 {
		return p, ErrInvalid
	}
	rows, e := s.pool.Query(ctx, `SELECT s.facility_id::text,s.variant_id::text,s.available_quantity,s.revision,s.available_quantity=COALESCE(l.total,0) FROM inventory.facility_stock s LEFT JOIN LATERAL(SELECT sum(delta) total FROM inventory.facility_stock_ledger l WHERE l.tenant_id=s.tenant_id AND l.country=s.country AND l.facility_id=s.facility_id AND l.variant_id=s.variant_id) l ON true WHERE s.tenant_id=$1 AND s.country=$2 AND s.facility_id=$3 AND ($4='' OR s.variant_id::text>$4) ORDER BY s.variant_id LIMIT $5`, tenant, country, facilityID, afterVariantID, limit+1)
	if e != nil {
		return p, e
	}
	defer rows.Close()
	for rows.Next() {
		var v Stock
		if e = rows.Scan(&v.FacilityID, &v.VariantID, &v.Available, &v.Revision, &v.Reconciled); e != nil {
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
		p.NextCursor = p.Items[len(p.Items)-1].VariantID
	}
	return p, nil
}
func (s *Service) StockLedger(ctx context.Context, tenant, country, facilityID string, beforeID int64, limit int) (StockLedgerPage, error) {
	p := StockLedgerPage{Items: []StockLedgerEntry{}}
	if ctx == nil || !scope(tenant, country) || !id(facilityID) || beforeID < 0 || limit < 1 || limit > 500 {
		return p, ErrInvalid
	}
	rows, e := s.pool.Query(ctx, `SELECT id,facility_id::text,variant_id::text,delta,kind,COALESCE(change_id,''),COALESCE(reservation_id::text,''),reference,created_at FROM inventory.facility_stock_ledger WHERE tenant_id=$1 AND country=$2 AND facility_id=$3 AND ($4=0 OR id<$4) ORDER BY id DESC LIMIT $5`, tenant, country, facilityID, beforeID, limit+1)
	if e != nil {
		return p, e
	}
	defer rows.Close()
	for rows.Next() {
		var v StockLedgerEntry
		if e = rows.Scan(&v.ID, &v.FacilityID, &v.VariantID, &v.Delta, &v.Kind, &v.ChangeID, &v.ReservationID, &v.Reference, &v.CreatedAt); e != nil {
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
