SET ROLE planext4u_ordering_owner;
CREATE VIEW ordering.settlement_catalog_sources AS SELECT id,tenant_id,country,customer_identity_id,checkout_snapshot FROM ordering.orders WHERE status='COMPLETED';
GRANT USAGE ON SCHEMA ordering TO planext4u_fulfillment_runtime;
GRANT SELECT ON ordering.settlement_catalog_sources,ordering.franchise_revenue_sources,ordering.franchise_cash_tenders TO planext4u_fulfillment_runtime,planext4u_admin_runtime;
RESET ROLE;
