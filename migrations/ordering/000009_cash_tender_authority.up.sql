SET ROLE planext4u_ordering_owner;
-- Preserve malformed completed rows; their NULL tender remains ineligible.
CREATE VIEW ordering.franchise_cash_tenders AS
 SELECT 'CATALOG'::text AS source_kind,o.id,o.tenant_id,o.country,o.customer_identity_id,
 CASE WHEN o.checkout_snapshot->'cash_tender' IS NULL OR o.checkout_snapshot->'cash_tender'='null'::jsonb THEN 0
 WHEN jsonb_typeof(o.checkout_snapshot->'cash_tender'->'amount'->'amount_minor')='number' THEN
  CASE WHEN (o.checkout_snapshot->'cash_tender'->'amount'->>'amount_minor')::numeric BETWEEN 1 AND 9007199254740991
   AND trunc((o.checkout_snapshot->'cash_tender'->'amount'->>'amount_minor')::numeric)=(o.checkout_snapshot->'cash_tender'->'amount'->>'amount_minor')::numeric
   AND o.checkout_snapshot->'cash_tender'->'amount'->>'currency'=o.checkout_snapshot->'total'->>'currency'
   AND o.checkout_snapshot->'cash_tender'->>'allocation_version'='minor-units-v1'
   THEN (o.checkout_snapshot->'cash_tender'->'amount'->>'amount_minor')::bigint END END AS amount_minor,
 CASE WHEN o.checkout_snapshot->'cash_tender'->>'debit_id' ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
 THEN (o.checkout_snapshot->'cash_tender'->>'debit_id')::uuid END AS debit_id,
 o.checkout_snapshot->>'checkout_reference' AS source_reference
 FROM ordering.orders o WHERE o.status='COMPLETED';
GRANT SELECT ON ordering.franchise_cash_tenders TO planext4u_admin_runtime;
RESET ROLE;
