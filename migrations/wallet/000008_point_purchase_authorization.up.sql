SET ROLE planext4u_wallet_owner;
ALTER TABLE wallet.ledger_entries ADD CONSTRAINT point_purchase_authorized_scope UNIQUE(id,tenant_id,country,customer_identity_id);
CREATE TABLE wallet.point_purchase_authorizations(
 debit_entry_id uuid PRIMARY KEY,tenant_id uuid NOT NULL,country char(2) NOT NULL,customer_identity_id uuid NOT NULL,
 idempotency_key text NOT NULL,source_reference text NOT NULL,points bigint NOT NULL CHECK(points>0),
 request_fingerprint char(64) NOT NULL,expires_at timestamptz NOT NULL,
 UNIQUE(tenant_id,country,customer_identity_id,idempotency_key),
 FOREIGN KEY(debit_entry_id,tenant_id,country,customer_identity_id) REFERENCES wallet.ledger_entries(id,tenant_id,country,customer_identity_id) DEFERRABLE INITIALLY DEFERRED
);
GRANT SELECT,INSERT ON wallet.point_purchase_authorizations TO planext4u_wallet_runtime;
CREATE FUNCTION wallet.enforce_point_purchase_authorization() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE authority wallet.point_purchase_authorizations%ROWTYPE;
BEGIN
 SELECT * INTO authority FROM wallet.point_purchase_authorizations WHERE debit_entry_id=NEW.id;
 IF FOUND AND (NEW.entry_type<>'DEBIT' OR NEW.tenant_id<>authority.tenant_id OR NEW.country<>authority.country
  OR NEW.customer_identity_id<>authority.customer_identity_id OR NEW.idempotency_key<>authority.idempotency_key
  OR NEW.source_reference<>authority.source_reference OR NEW.delta_points<>-authority.points
  OR NEW.request_fingerprint<>authority.request_fingerprint OR NEW.created_at>=authority.expires_at OR clock_timestamp()>=authority.expires_at) THEN
  RAISE EXCEPTION 'purchase points consent expired or changed' USING ERRCODE='23514',CONSTRAINT='point_purchase_consent_deadline';
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER point_purchase_authorization BEFORE INSERT ON wallet.ledger_entries FOR EACH ROW EXECUTE FUNCTION wallet.enforce_point_purchase_authorization();
COMMENT ON TABLE wallet.point_purchase_authorizations IS 'Immutable original points-purchase deadlines, committed atomically with their exact debit. Expiry prevents a first debit and never erases an already committed receipt.';
RESET ROLE;
