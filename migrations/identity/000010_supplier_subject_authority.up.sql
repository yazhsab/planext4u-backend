SET ROLE planext4u_identity_owner;
CREATE VIEW identity.supplier_subject_authority AS SELECT i.id,i.tenant_id,
 i.disabled_at IS NULL AND EXISTS(SELECT 1 FROM identity.identity_roles r WHERE r.identity_id=i.id AND r.role IN('VENDOR','RESTAURANT_VENDOR')) AS is_supplier,
 i.disabled_at IS NULL AND EXISTS(SELECT 1 FROM identity.identity_roles r WHERE r.identity_id=i.id AND r.role='CUSTOMER') AS is_customer FROM identity.identities i;
GRANT USAGE ON SCHEMA identity TO planext4u_food_runtime,planext4u_booking_runtime;
GRANT SELECT ON identity.supplier_subject_authority TO planext4u_food_runtime,planext4u_booking_runtime,planext4u_admin_runtime;
RESET ROLE;
