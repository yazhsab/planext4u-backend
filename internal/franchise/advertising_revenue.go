package franchise

import "context"

// The fulfillment-owned contract marks the paired advertising deployment.
// Older laptop schemas keep their purchased-source behavior. Once installed,
// missing grants or an unavailable advertising owner propagate as errors; no
// caller may quietly omit advertising from a close or payout reconciliation.
func franchiseRevenueSourcesSQL(ctx context.Context, q revenueQuerier) (string, error) {
	var installed bool
	if err := q.QueryRow(ctx, `SELECT to_regclass('fulfillment.franchise_advertising_contract') IS NOT NULL`).Scan(&installed); err != nil {
		return "", err
	}
	if !installed {
		return revenueSourcesSQL, nil
	}
	var version string
	if err := q.QueryRow(ctx, `SELECT recognition_version FROM fulfillment.franchise_advertising_contract`).Scan(&version); err != nil {
		return "", err
	}
	if version != "advertising-geography-v1" {
		return "", ErrIncomplete
	}
	return purchaseSourcesSQL + `, sources AS (
 SELECT * FROM purchase_sources
 UNION ALL
 SELECT source_kind,id,tenant_id,country,customer_identity_id,completed_at,postal_code,currency,revenue_minor,eligible,authority
 FROM configuration.advertising_geographic_revenue_sources WHERE tenant_id=$1 AND country=$2
) `, nil
}
