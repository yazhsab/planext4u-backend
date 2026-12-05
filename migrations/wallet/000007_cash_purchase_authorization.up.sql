SET ROLE planext4u_wallet_owner;
ALTER TABLE wallet.cash_reservations ADD CONSTRAINT cash_reservation_authorized_scope UNIQUE(id,tenant_id,country,customer_identity_id);
CREATE TABLE wallet.cash_reservation_authorizations(
 reservation_id uuid PRIMARY KEY,tenant_id uuid NOT NULL,country char(2) NOT NULL,customer_identity_id uuid NOT NULL,
 expires_at timestamptz NOT NULL,created_at timestamptz NOT NULL,
 FOREIGN KEY(reservation_id,tenant_id,country,customer_identity_id) REFERENCES wallet.cash_reservations(id,tenant_id,country,customer_identity_id)
);
GRANT SELECT,INSERT ON wallet.cash_reservation_authorizations TO planext4u_wallet_runtime;
CREATE FUNCTION wallet.enforce_cash_purchase_authorization() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE deadline timestamptz;
BEGIN
 IF NEW.entry_type='DEBIT' AND NEW.reservation_id IS NOT NULL THEN
  SELECT expires_at INTO deadline FROM wallet.cash_reservation_authorizations WHERE reservation_id=NEW.reservation_id AND tenant_id=NEW.tenant_id AND country=NEW.country AND customer_identity_id=NEW.customer_identity_id;
  IF deadline IS NOT NULL AND (NEW.created_at>=deadline OR clock_timestamp()>=deadline) THEN
   RAISE EXCEPTION 'purchase cash consent expired' USING ERRCODE='23514',CONSTRAINT='cash_purchase_consent_deadline';
  END IF;
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER cash_purchase_authorization BEFORE INSERT ON wallet.cash_ledger_entries FOR EACH ROW EXECUTE FUNCTION wallet.enforce_cash_purchase_authorization();
COMMENT ON TABLE wallet.cash_reservation_authorizations IS 'Immutable original purchase deadlines. Expiry prevents a first debit but never automatically frees an unknown reservation or erases an already committed receipt.';
RESET ROLE;
