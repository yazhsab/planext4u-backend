SET ROLE planext4u_supply_owner;
CREATE VIEW supply.settlement_vendor_payees AS
 SELECT tenant_id,country,vendor_identity_id,revision,bank_reference,bank_holder_name
 FROM supply.vendor_applications WHERE status='APPROVED' AND verified AND bank_status='VERIFIED' AND bank_reference IS NOT NULL;
GRANT USAGE ON SCHEMA supply TO planext4u_fulfillment_runtime,planext4u_admin_runtime;
GRANT SELECT ON supply.settlement_vendor_payees TO planext4u_fulfillment_runtime,planext4u_admin_runtime;
RESET ROLE;
