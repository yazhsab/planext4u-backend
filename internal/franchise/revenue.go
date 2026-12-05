package franchise

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/financial"
)

const (
	SourceCatalog     = "CATALOG"
	SourceFood        = "FOOD"
	SourceBooking     = "BOOKING"
	SourceAdvertising = "ADVERTISING"
)

func normalizeRecord(v *ProfitRecord) bool {
	if v.SourceKind == "" && v.SourceID == "" && v.OrderID != "" {
		v.SourceKind, v.SourceID = SourceCatalog, v.OrderID
	}
	if v.SourceKind == SourceCatalog && v.SourceID == "" {
		v.SourceID = v.OrderID
	}
	if v.SourceKind != SourceCatalog && v.SourceKind != SourceFood && v.SourceKind != SourceBooking && v.SourceKind != SourceAdvertising {
		return false
	}
	if !validID(v.SourceID) || v.OrderID != "" && (v.SourceKind != SourceCatalog || v.SourceID != v.OrderID) {
		return false
	}
	if v.SourceKind == SourceCatalog {
		v.OrderID = v.SourceID
	} else {
		v.OrderID = ""
	}
	return true
}

func (v ProfitRecord) source() SourceReference { return SourceReference{v.SourceKind, v.SourceID} }

// The projections are owned and granted by their source services. Cross-domain
// joins live at this read boundary, not in migrations that would break ownership.
// A WALLET payment's face amount is never counted as provider cash as well as
// tender. A booking advance qualifies only with a separate verified final receipt.
const purchaseSourcesSQL = `WITH base_sources AS (
 SELECT * FROM ordering.franchise_revenue_sources WHERE tenant_id=$1 AND country=$2
 UNION ALL SELECT * FROM food.franchise_revenue_sources WHERE tenant_id=$1 AND country=$2
 UNION ALL SELECT * FROM booking.franchise_revenue_sources WHERE tenant_id=$1 AND country=$2
), cash_sources AS (
 SELECT * FROM ordering.franchise_cash_tenders
 UNION ALL SELECT * FROM food.franchise_cash_tenders
 UNION ALL SELECT * FROM booking.franchise_cash_tenders
), raw_sources AS (
 SELECT b.*,CASE WHEN c.id IS NULL THEN 0 ELSE c.amount_minor END AS cash_tender_minor,
 c.debit_id AS cash_debit_id,c.source_reference AS cash_reference
 FROM base_sources b LEFT JOIN cash_sources c ON c.source_kind=b.source_kind AND c.id=b.id AND c.tenant_id=b.tenant_id AND c.country=b.country AND c.customer_identity_id=b.customer_identity_id
), invalid_cash_accounts AS (
 SELECT a.tenant_id,a.country,a.customer_identity_id,a.currency FROM wallet.cash_finance_accounts a
 WHERE a.balance_minor<0 OR a.balance_minor<>a.ledger_minor OR a.funding_ledger_minor<>a.funded_minor
 OR EXISTS(SELECT 1 FROM wallet.cash_funding_requirements t
  LEFT JOIN payment.cash_wallet_funding_facts p ON p.id=t.payment_id AND p.tenant_id=t.tenant_id AND p.country=t.country AND p.customer_identity_id=t.customer_identity_id
  LEFT JOIN payment.hosted_initialization_authority h ON h.payment_id=t.payment_id AND h.tenant_id=t.tenant_id AND h.country=t.country AND h.customer_identity_id=t.customer_identity_id
  WHERE t.tenant_id=a.tenant_id AND t.country=a.country AND t.customer_identity_id=a.customer_identity_id AND t.currency=a.currency
  AND (p.id IS NULL OR h.payment_id IS NULL OR h.expires_at<>t.expires_at OR p.order_reference<>'cash-topup-'||t.topup_id::text
   OR p.amount_minor<>t.amount_minor OR p.currency<>t.currency OR p.method<>t.payment_method
   OR p.refunded_minor<>t.refunded_minor OR p.pending_refund_minor>0 OR p.status NOT IN ('CAPTURED','RECONCILED','REFUNDED') OR t.state='REQUIRES_REVIEW'))
), cash_uses AS (
 SELECT c.id,count(*) AS uses FROM raw_sources s JOIN wallet.cash_debit_receipts c ON s.cash_tender_minor>0
 AND c.id=s.cash_debit_id AND c.tenant_id=s.tenant_id AND c.country=s.country AND c.customer_identity_id=s.customer_identity_id GROUP BY c.id
), receipt_uses AS (
 SELECT payment_id,count(*) AS uses FROM (
  SELECT payment_id FROM raw_sources
  UNION ALL SELECT b.payment_id FROM raw_sources s JOIN booking.franchise_final_balance_receipts b
   ON s.source_kind='BOOKING' AND b.booking_id=s.id AND b.tenant_id=s.tenant_id AND b.country=s.country
 ) receipts GROUP BY payment_id
), wallet_uses AS (
 SELECT w.id,count(*) AS uses FROM raw_sources s JOIN wallet.franchise_debit_receipts w
 ON s.expected_wallet_points>0 AND w.tenant_id=s.tenant_id AND w.country=s.country
 AND w.customer_identity_id=s.customer_identity_id AND w.source_reference=s.wallet_reference
 AND (s.wallet_debit_id IS NULL OR w.id=s.wallet_debit_id) GROUP BY w.id
), purchase_sources AS (
 SELECT s.source_kind,s.id,s.tenant_id,s.country,s.customer_identity_id,s.completed_at,s.postal_code,s.currency,s.revenue_minor+s.cash_tender_minor AS revenue_minor,
 COALESCE(
 s.completed_at IS NOT NULL AND s.postal_code<>'' AND s.currency ~ '^[A-Z]{3}$'
 AND s.revenue_minor BETWEEN 0 AND 9007199254740991
 AND s.cash_tender_minor BETWEEN 0 AND 9007199254740991
 AND s.revenue_minor+s.cash_tender_minor BETWEEN 0 AND 9007199254740991
 AND s.expected_payment_minor BETWEEN 0 AND 9007199254740991
 AND s.wallet_tender_minor BETWEEN 0 AND 9007199254740991
 AND s.expected_wallet_points BETWEEN 0 AND 9007199254740991
 AND r.id IS NOT NULL AND r.customer_identity_id=s.customer_identity_id
 AND ru.uses=1
 AND r.order_reference=s.expected_order_reference AND r.method=s.payment_method
 AND r.amount_minor=s.expected_payment_minor AND r.currency=s.currency
 AND (CASE WHEN s.payment_method='WALLET' THEN
   s.expected_payment_minor=0 OR (s.source_kind<>'CATALOG' AND s.wallet_tender_minor=s.expected_payment_minor)
   ELSE s.payment_method IN ('RAZORPAY','PAYSTACK','COD') END)
 AND (CASE WHEN s.wallet_tender_minor>0 THEN s.expected_wallet_points>0 AND w.id IS NOT NULL
   AND w.points=s.expected_wallet_points AND w.unreversed AND (s.wallet_debit_id IS NOT NULL OR w.debit_count=1) AND wu.uses=1
   ELSE s.expected_wallet_points=0 AND s.wallet_debit_id IS NULL END)
 AND (CASE WHEN s.cash_tender_minor>0 THEN
  cw.id IS NOT NULL AND cw.source_kind=s.source_kind AND cw.source_reference=s.cash_reference
  AND cw.amount_minor=s.cash_tender_minor AND cw.currency=s.currency AND cw.created_at<=s.completed_at AND cw.unrefunded AND cu.uses=1
  AND ca.tenant_id IS NOT NULL AND ci.tenant_id IS NULL
  ELSE s.cash_tender_minor=0 AND s.cash_debit_id IS NULL END)
 AND (CASE WHEN b.payment_id IS NULL THEN true ELSE
   s.source_kind='BOOKING' AND b.customer_identity_id=s.customer_identity_id
   AND b.original_payment_id=s.payment_id AND b.original_payment_method=s.payment_method
   AND b.price_minor=s.revenue_minor+s.cash_tender_minor
   AND b.advance_minor=(CASE WHEN s.payment_method='WALLET' THEN 0 ELSE s.expected_payment_minor END)::numeric+s.wallet_tender_minor+s.cash_tender_minor
   AND b.amount_minor>0 AND b.currency=s.currency AND b.payment_id<>s.payment_id
   AND br.id IS NOT NULL AND br.customer_identity_id=s.customer_identity_id
   AND bru.uses=1
   AND br.amount_minor=b.amount_minor AND br.currency=s.currency
   AND br.method=b.payment_method AND br.method IN ('RAZORPAY','PAYSTACK')
   AND br.order_reference=b.expected_order_reference END)
 AND s.revenue_minor+s.cash_tender_minor=(CASE WHEN s.payment_method='WALLET' THEN 0 ELSE s.expected_payment_minor END)::numeric+s.wallet_tender_minor+COALESCE(b.amount_minor,0)+s.cash_tender_minor,false) AS eligible,
 jsonb_build_object('recognition_version','earned-revenue-v1','source_kind',s.source_kind,'source_id',s.id,'customer_id',s.customer_identity_id,
  'completed_epoch',extract(epoch FROM s.completed_at),'postal_code',s.postal_code,'currency',s.currency,
  'revenue_minor',s.revenue_minor+s.cash_tender_minor,'payment_id',s.payment_id,'payment_minor',s.expected_payment_minor,
  'payment_method',s.payment_method,'payment_reference',s.expected_order_reference,
  'wallet_debit_id',w.id,'wallet_points',s.expected_wallet_points,'wallet_tender_minor',s.wallet_tender_minor,
  'balance_payment_id',b.payment_id,'balance_minor',b.amount_minor,'balance_reference',b.expected_order_reference,
  'balance_original_payment_id',b.original_payment_id,'balance_price_minor',b.price_minor,'balance_advance_minor',b.advance_minor)
 || CASE WHEN s.cash_tender_minor>0 THEN jsonb_build_object('cash_debit_id',cw.id,'cash_tender_minor',s.cash_tender_minor,'cash_reference',s.cash_reference) ELSE '{}'::jsonb END AS authority
 FROM raw_sources s
 LEFT JOIN wallet.cash_debit_receipts cw ON cw.id=s.cash_debit_id AND cw.tenant_id=s.tenant_id AND cw.country=s.country AND cw.customer_identity_id=s.customer_identity_id
 LEFT JOIN cash_uses cu ON cu.id=cw.id
 LEFT JOIN wallet.cash_finance_accounts ca ON ca.tenant_id=s.tenant_id AND ca.country=s.country AND ca.customer_identity_id=s.customer_identity_id AND ca.currency=s.currency
 LEFT JOIN invalid_cash_accounts ci ON ci.tenant_id=ca.tenant_id AND ci.country=ca.country AND ci.customer_identity_id=ca.customer_identity_id AND ci.currency=ca.currency
 LEFT JOIN payment.franchise_payment_receipts r ON r.id=s.payment_id AND r.tenant_id=s.tenant_id AND r.country=s.country
 LEFT JOIN receipt_uses ru ON ru.payment_id=s.payment_id
 LEFT JOIN wallet.franchise_debit_receipts w ON s.expected_wallet_points>0 AND w.tenant_id=s.tenant_id AND w.country=s.country
  AND w.customer_identity_id=s.customer_identity_id AND w.source_reference=s.wallet_reference
  AND (s.wallet_debit_id IS NULL OR w.id=s.wallet_debit_id)
 LEFT JOIN wallet_uses wu ON wu.id=w.id
 LEFT JOIN booking.franchise_final_balance_receipts b ON s.source_kind='BOOKING' AND b.booking_id=s.id AND b.tenant_id=s.tenant_id AND b.country=s.country
 LEFT JOIN payment.franchise_payment_receipts br ON br.id=b.payment_id AND br.tenant_id=s.tenant_id AND br.country=s.country
 LEFT JOIN receipt_uses bru ON bru.payment_id=b.payment_id
) `

// Supplier payouts consume purchased sources only. Advertising receipts never
// establish an amount payable to a merchant or a service provider.
const revenueSourcesSQL = purchaseSourcesSQL + `, sources AS (SELECT * FROM purchase_sources) `

type revenueFact struct {
	Reference            SourceReference
	RevenueMinor         int64
	Currency, PostalCode string
	CompletedAt          time.Time
	Authority            json.RawMessage
}

// EarnedSource is the independently checked purchased tender authority. It is
// intentionally separate from period costs, profit claims and payout approval.
type EarnedSource struct {
	RevenueMinor int64
	Currency     string
	CompletedAt  time.Time
	Authority    json.RawMessage
}

// ValidateEarnedSource runs in the recipient payout's transaction. Deposits,
// pending receipts, returned points and invalid purchased terms cannot qualify.
func ValidateEarnedSource(ctx context.Context, tx pgx.Tx, tenant, country, kind, id string) (EarnedSource, error) {
	ref := SourceReference{SourceKind: kind, SourceID: id}
	facts, err := ValidateEarnedSources(ctx, tx, tenant, country, []SourceReference{ref})
	return facts[ref], err
}

// ValidateEarnedSources evaluates shared receipt-use and funding-pool checks
// once per recipient reservation. Invalid/missing purchased facts are distinct
// from database outages and context cancellation.
func ValidateEarnedSources(ctx context.Context, tx pgx.Tx, tenant, country string, refs []SourceReference) (map[SourceReference]EarnedSource, error) {
	if ctx == nil || tx == nil || !validScope(tenant, country) || len(refs) < 1 || len(refs) > 1000 {
		return nil, ErrInvalid
	}
	keys := make([]string, 0, len(refs))
	seen := map[SourceReference]bool{}
	for _, ref := range refs {
		if !validID(ref.SourceID) || (ref.SourceKind != SourceCatalog && ref.SourceKind != SourceFood && ref.SourceKind != SourceBooking) || seen[ref] {
			return nil, ErrInvalid
		}
		seen[ref] = true
		keys = append(keys, ref.SourceKind+":"+ref.SourceID)
	}
	rows, err := tx.Query(ctx, revenueSourcesSQL+`SELECT source_kind,id::text,CASE WHEN eligible THEN revenue_minor ELSE 0 END::bigint,COALESCE(currency,''),COALESCE(completed_at,'epoch'::timestamptz),authority,eligible FROM sources WHERE source_kind||':'||id::text=ANY($3::text[])`, tenant, country, keys)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	facts := make(map[SourceReference]EarnedSource, len(refs))
	incomplete := false
	for rows.Next() {
		var ref SourceReference
		var v EarnedSource
		var eligible bool
		if err = rows.Scan(&ref.SourceKind, &ref.SourceID, &v.RevenueMinor, &v.Currency, &v.CompletedAt, &v.Authority, &eligible); err != nil {
			return nil, err
		}
		if !eligible || v.RevenueMinor < 0 || v.RevenueMinor > financial.MaxSafeMinor || !seen[ref] {
			incomplete = true
		}
		if _, duplicate := facts[ref]; duplicate {
			incomplete = true
		}
		facts[ref] = v
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if incomplete || len(facts) != len(refs) {
		return nil, ErrIncomplete
	}
	return facts, nil
}

func sameAuthority(a, b []byte) bool {
	var left, right any
	decode := func(raw []byte, out *any) error {
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		return d.Decode(out)
	}
	if decode(a, &left) != nil || decode(b, &right) != nil {
		return false
	}
	x, _ := json.Marshal(left)
	y, _ := json.Marshal(right)
	return bytes.Equal(x, y)
}

func source(ctx context.Context, tx pgx.Tx, a Authorization, ref SourceReference) (revenueFact, error) {
	v := revenueFact{Reference: ref}
	query, err := franchiseRevenueSourcesSQL(ctx, tx)
	if err != nil {
		return v, err
	}
	var eligible bool
	err = tx.QueryRow(ctx, query+`SELECT CASE WHEN eligible THEN revenue_minor ELSE 0 END::bigint,
 COALESCE(currency,''),COALESCE(postal_code,''),COALESCE(completed_at,'epoch'::timestamptz),authority,eligible FROM sources
 WHERE tenant_id=$1 AND country=$2 AND source_kind=$3 AND id=$4`, a.TenantID, a.Country, ref.SourceKind, ref.SourceID).Scan(&v.RevenueMinor, &v.Currency, &v.PostalCode, &v.CompletedAt, &v.Authority, &eligible)
	if errors.Is(err, pgx.ErrNoRows) {
		return v, ErrIncomplete
	}
	if err != nil {
		return v, err
	}
	if !eligible {
		return v, ErrIncomplete
	}
	if v.RevenueMinor < 0 || v.RevenueMinor > financial.MaxSafeMinor {
		return v, ErrInvalid
	}
	return v, nil
}

// batchValiditySQL is used by both statement reconciliation and payout preflight.
// Historical catalog snapshots are matched to their stored recognition facts;
// newly approved sources additionally require the exact saved authority snapshot.
const batchValiditySQL = `SELECT b.id,b.state='POSTED'
 AND count(c.order_id)=COALESCE((b.snapshot->>'source_count')::bigint,jsonb_array_length(b.snapshot->'source_order_ids'),-1)
 AND (count(c.order_id)>0 OR NOT EXISTS(SELECT 1 FROM fulfillment.franchise_profit_entries e
  WHERE e.tenant_id=b.tenant_id AND e.country=b.country AND e.batch_id=b.id AND e.kind='ACCRUAL' AND e.amount_minor>0))
 AND NOT EXISTS(SELECT 1 FROM sources unclaimed WHERE ((unclaimed.completed_at>=b.starts_at AND unclaimed.completed_at<b.ends_at) OR unclaimed.completed_at IS NULL)
  AND NOT EXISTS(SELECT 1 FROM fulfillment.franchise_source_claims claimed WHERE claimed.batch_id=b.id AND claimed.tenant_id=b.tenant_id AND claimed.country=b.country
   AND claimed.source_kind=unclaimed.source_kind AND claimed.order_id=unclaimed.id))
 AND COALESCE(bool_and(CASE WHEN c.order_id IS NULL THEN true ELSE
   s.eligible AND s.id IS NOT NULL AND k.order_id IS NOT NULL
   AND k.revenue_minor=s.revenue_minor AND k.currency=s.currency AND k.recognized_at=s.completed_at
   AND (k.source_snapshot IS NULL OR k.source_snapshot=s.authority) END),false) AS eligible
 FROM fulfillment.franchise_batches b
 LEFT JOIN fulfillment.franchise_source_claims c ON c.batch_id=b.id AND c.tenant_id=b.tenant_id AND c.country=b.country
 LEFT JOIN fulfillment.franchise_costs k ON k.tenant_id=c.tenant_id AND k.country=c.country AND k.source_kind=c.source_kind AND k.order_id=c.order_id
 LEFT JOIN sources s ON s.tenant_id=c.tenant_id AND s.country=c.country AND s.source_kind=c.source_kind AND s.id=c.order_id
 WHERE b.tenant_id=$1 AND b.country=$2 AND b.id=ANY($3::uuid[]) GROUP BY b.id`

// ValidatePayableBatch must run in the payout reservation transaction. The shared
// scope lock serializes it with cost changes, period close and reversal. Returned
// success is current authority, never an operator-provided success flag.
func ValidatePayableBatch(ctx context.Context, tx pgx.Tx, tenant, country, batchID string) error {
	if tx == nil || !validScope(tenant, country) || !validID(batchID) {
		return ErrInvalid
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "franchise:"+tenant+":"+country); err != nil {
		return err
	}
	eligibility, err := batchEligibility(ctx, tx, tenant, country, []string{batchID})
	if err != nil {
		return err
	}
	eligible, found := eligibility[batchID]
	if !found {
		return ErrConflict
	}
	if !eligible {
		return ErrIncomplete
	}
	return nil
}

type revenueQuerier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}

func batchEligibility(ctx context.Context, q revenueQuerier, tenant, country string, ids []string) (map[string]bool, error) {
	result := map[string]bool{}
	if len(ids) == 0 {
		return result, nil
	}
	query, err := franchiseRevenueSourcesSQL(ctx, q)
	if err != nil {
		return nil, err
	}
	rows, err := q.Query(ctx, query+batchValiditySQL, tenant, country, ids)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id string
		var valid bool
		if err = rows.Scan(&id, &valid); err != nil {
			rows.Close()
			return nil, err
		}
		result[id] = valid
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	// Only explicit new-version statements use the new paired reader. Legacy
	// runtimes retain their exact old-schema behavior and generic supplier
	// earned-source validation remains strict after every refund.
	for _, id := range ids {
		if result[id] {
			continue
		}
		valid, e := retainedBatchEligibility(ctx, q, tenant, country, id)
		if e != nil {
			return nil, e
		}
		if valid {
			result[id] = true
		}
	}
	return result, nil
}

// PayableBatchEligibility performs a bounded bulk preflight in the caller's
// transaction; absent IDs are never considered eligible.
func PayableBatchEligibility(ctx context.Context, tx pgx.Tx, tenant, country string, ids []string) (map[string]bool, error) {
	if tx == nil || !validScope(tenant, country) || len(ids) > 1000 {
		return nil, ErrInvalid
	}
	for _, id := range ids {
		if !validID(id) {
			return nil, ErrInvalid
		}
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "franchise:"+tenant+":"+country); err != nil {
		return nil, err
	}
	return batchEligibility(ctx, tx, tenant, country, ids)
}
