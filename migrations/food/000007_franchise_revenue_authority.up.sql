SET ROLE planext4u_food_owner;
CREATE VIEW food.franchise_revenue_sources AS
SELECT 'FOOD'::text AS source_kind,o.id,o.tenant_id,o.country,o.customer_identity_id,
 (SELECT min(t.created_at) FROM food.order_timeline t WHERE t.order_id=o.id AND t.status='DELIVERED') AS completed_at,
 o.postal_code,o.currency,o.total_minor::numeric AS revenue_minor,
 NULLIF(o.payment_reference,'')::uuid AS payment_id,o.total_minor AS expected_payment_minor,
 o.id::text AS expected_order_reference,o.payment_method,o.wallet_debit_entry_id AS wallet_debit_id,
 o.id::text AS wallet_reference,
 CASE WHEN o.payment_method='WALLET' THEN o.total_minor ELSE 0 END AS wallet_tender_minor,
 CASE WHEN o.payment_method='WALLET' THEN (i.authorized_terms->>'WalletPoints')::bigint ELSE 0 END AS expected_wallet_points
FROM food.orders o LEFT JOIN food.place_intents i ON i.id=o.id AND i.tenant_id=o.tenant_id AND i.country=o.country AND i.customer_identity_id=o.customer_identity_id
WHERE o.status='DELIVERED';
CREATE INDEX franchise_food_completion ON food.order_timeline(order_id,created_at) WHERE status='DELIVERED';
GRANT USAGE ON SCHEMA food TO planext4u_admin_runtime;
GRANT SELECT ON food.franchise_revenue_sources TO planext4u_admin_runtime;
RESET ROLE;
