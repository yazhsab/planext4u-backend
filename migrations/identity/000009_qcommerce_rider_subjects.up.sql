SET ROLE planext4u_identity_owner;
CREATE VIEW identity.qcommerce_rider_subjects AS SELECT i.id,i.tenant_id FROM identity.identities i
 WHERE i.disabled_at IS NULL AND EXISTS(SELECT 1 FROM identity.identity_roles r WHERE r.identity_id=i.id AND r.role='RIDER');
GRANT SELECT ON identity.qcommerce_rider_subjects TO planext4u_admin_runtime,planext4u_commerce_runtime,planext4u_fulfillment_runtime;
RESET ROLE;
