SET ROLE planext4u_commerce_owner;
CREATE INDEX settlement_purchase_order ON commerce.checkout_place_intents(tenant_id,country,customer_identity_id,(progress->>'order_id')) WHERE state='COMPLETED';
CREATE VIEW commerce.settlement_purchase_authority AS SELECT id,tenant_id,country,customer_identity_id,authorized_terms,progress FROM commerce.checkout_place_intents WHERE state='COMPLETED';
GRANT USAGE ON SCHEMA commerce TO planext4u_fulfillment_runtime,planext4u_admin_runtime;
GRANT SELECT ON commerce.settlement_purchase_authority TO planext4u_fulfillment_runtime,planext4u_admin_runtime;
RESET ROLE;
