SET ROLE planext4u_ordering_owner;
CREATE VIEW ordering.franchise_revenue_sources AS
SELECT 'CATALOG'::text AS source_kind,o.id,o.tenant_id,o.country,o.customer_identity_id,
 (SELECT min(t.created_at) FROM ordering.timeline_events t WHERE t.order_id=o.id AND t.status='COMPLETED') AS completed_at,
 o.checkout_snapshot->'address'->>'postal_code' AS postal_code,
 o.checkout_snapshot->'total'->>'currency' AS currency,
 (o.checkout_snapshot->'total'->>'amount_minor')::numeric + COALESCE((o.checkout_snapshot->'wallet_applied'->>'amount_minor')::numeric,0) AS revenue_minor,
 NULLIF(o.checkout_snapshot->>'payment_id','')::uuid AS payment_id,
 (o.checkout_snapshot->'total'->>'amount_minor')::bigint AS expected_payment_minor,
 NULLIF(o.checkout_snapshot->>'checkout_reference','') AS expected_order_reference,
 o.checkout_snapshot->>'payment_method' AS payment_method,
 NULL::uuid AS wallet_debit_id,
 NULLIF(o.checkout_snapshot->>'checkout_reference','') AS wallet_reference,
 COALESCE((o.checkout_snapshot->'wallet_applied'->>'amount_minor')::bigint,0) AS wallet_tender_minor,
 CASE WHEN COALESCE((o.checkout_snapshot->'wallet_applied'->>'amount_minor')::bigint,0)=0 THEN 0
  WHEN (o.checkout_snapshot->>'wallet_point_value_minor')::bigint>0
   AND (o.checkout_snapshot->'wallet_applied'->>'amount_minor')::bigint % NULLIF((o.checkout_snapshot->>'wallet_point_value_minor')::bigint,0)=0
  THEN (o.checkout_snapshot->'wallet_applied'->>'amount_minor')::bigint/NULLIF((o.checkout_snapshot->>'wallet_point_value_minor')::bigint,0) END AS expected_wallet_points
FROM ordering.orders o WHERE o.status='COMPLETED';
CREATE INDEX franchise_order_completion ON ordering.timeline_events(order_id,created_at) WHERE status='COMPLETED';
GRANT SELECT ON ordering.franchise_revenue_sources TO planext4u_admin_runtime;
RESET ROLE;
