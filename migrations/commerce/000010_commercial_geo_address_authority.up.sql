SET ROLE planext4u_commerce_owner;
CREATE VIEW commerce.geographic_address_authority AS SELECT id,tenant_id,country,customer_identity_id,
 revision,active,serviceable,label,line1,line2,postal_code,locality,latitude,longitude FROM commerce.customer_addresses;
GRANT USAGE ON SCHEMA commerce TO planext4u_admin_runtime;
GRANT SELECT ON commerce.geographic_address_authority TO planext4u_admin_runtime,planext4u_commerce_runtime;
CREATE FUNCTION commerce.lock_geographic_address_mutation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 PERFORM pg_advisory_xact_lock(hashtextextended('commercialgeo:'||OLD.tenant_id::text,0));
 IF TG_OP='UPDATE' AND NEW.tenant_id<>OLD.tenant_id THEN RAISE EXCEPTION 'address tenant is immutable'; END IF;
 IF TG_OP='DELETE' THEN RETURN OLD; END IF; RETURN NEW;
END $$;
CREATE TRIGGER geographic_address_mutation BEFORE UPDATE OR DELETE ON commerce.customer_addresses
 FOR EACH ROW EXECUTE FUNCTION commerce.lock_geographic_address_mutation();
RESET ROLE;
