package settlementsource

import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5"
)

type SupplierCandidate struct{ Key, TenantID, Country, SourceKind, SourceID, AccountID string }

// DiscoverSupplierSources is a bounded catch-up scan of completed, newly
// authorized sources which have no canonical supplier ledger entry yet. Cursor
// order is a scan aid, not completion time: callers must wrap at end and repeat
// full passes so an older identifier completing later is never skipped forever.
// Failed/unknown and zero-net candidates need durable owner retry/review records;
// discovery itself never invents a payable or suppresses an unsupported outcome.
func DiscoverSupplierSources(ctx context.Context, tx pgx.Tx, after string, limit int) ([]SupplierCandidate, error) {
	if ctx == nil || tx == nil || len(after) > 300 || strings.TrimSpace(after) != after || limit < 1 || limit > 500 {
		return nil, ErrInvalid
	}
	rows, err := tx.Query(ctx, `WITH candidates AS(
 SELECT DISTINCT 'CATALOG'::text source_kind,o.id,o.tenant_id,o.country,COALESCE(line->>'vendor_id','') account
 FROM ordering.settlement_catalog_sources o
 JOIN commerce.settlement_purchase_authority i ON i.tenant_id=o.tenant_id AND i.country=o.country AND i.customer_identity_id=o.customer_identity_id AND i.progress->>'order_id'=o.id::text
 CROSS JOIN LATERAL jsonb_array_elements(CASE WHEN jsonb_typeof(o.checkout_snapshot->'lines')='array' THEN o.checkout_snapshot->'lines' ELSE '[]'::jsonb END) line
 WHERE i.authorized_terms->'Quote'->>'commercial_policy_version'='prd-finance-v1'
 UNION ALL SELECT 'FOOD',id,tenant_id,country,COALESCE(authorized_terms->'Supplier'->>'payee_id','') FROM food.settlement_sources WHERE authorized_terms->'Supplier' IS NOT NULL AND authorized_terms->'Supplier'<>'null'::jsonb
 UNION ALL SELECT 'BOOKING',id,tenant_id,country,COALESCE(authorized_terms->'Supplier'->>'payee_id','') FROM booking.settlement_sources WHERE authorized_terms->'Supplier' IS NOT NULL AND authorized_terms->'Supplier'<>'null'::jsonb
), missing AS(
 SELECT source_kind||':'||id::text||':'||account cursor_key,* FROM candidates s
 WHERE NOT EXISTS(SELECT 1 FROM fulfillment.ledger_entries l WHERE l.tenant_id=s.tenant_id AND l.country=s.country AND l.account_identity_id::text=s.account AND l.source_kind=s.source_kind AND l.reference_id=s.id)
)
SELECT cursor_key,tenant_id::text,country,source_kind,id::text,account FROM missing WHERE cursor_key>$1 ORDER BY cursor_key LIMIT $2`, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []SupplierCandidate{}
	for rows.Next() {
		var v SupplierCandidate
		if err = rows.Scan(&v.Key, &v.TenantID, &v.Country, &v.SourceKind, &v.SourceID, &v.AccountID); err != nil {
			return nil, err
		}
		result = append(result, v)
	}
	return result, rows.Err()
}
