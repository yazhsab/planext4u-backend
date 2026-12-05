SET ROLE planext4u_wallet_owner;
DROP TRIGGER cash_purchase_authorization ON wallet.cash_ledger_entries;
DROP FUNCTION wallet.enforce_cash_purchase_authorization();
DROP TABLE wallet.cash_reservation_authorizations;
ALTER TABLE wallet.cash_reservations DROP CONSTRAINT cash_reservation_authorized_scope;
RESET ROLE;
