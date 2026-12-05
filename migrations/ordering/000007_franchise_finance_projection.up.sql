SET ROLE planext4u_ordering_owner;
CREATE VIEW ordering.franchise_finance_orders AS
SELECT o.id,o.tenant_id,o.country,o.checkout_snapshot,
 (SELECT min(t.created_at) FROM ordering.timeline_events t WHERE t.order_id=o.id AND t.status='COMPLETED') AS completed_at
FROM ordering.orders o WHERE o.status='COMPLETED';
GRANT USAGE ON SCHEMA ordering TO planext4u_admin_runtime;
GRANT SELECT ON ordering.franchise_finance_orders TO planext4u_admin_runtime;
RESET ROLE;
