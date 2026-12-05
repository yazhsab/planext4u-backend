SET ROLE planext4u_wallet_owner;
DROP TRIGGER point_purchase_authorization ON wallet.ledger_entries;
DROP FUNCTION wallet.enforce_point_purchase_authorization();
DROP TABLE wallet.point_purchase_authorizations;
ALTER TABLE wallet.ledger_entries DROP CONSTRAINT point_purchase_authorized_scope;
RESET ROLE;
