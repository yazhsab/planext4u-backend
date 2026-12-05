SET ROLE planext4u_supply_owner;
CREATE VIEW supply.geographic_vendor_authority AS SELECT tenant_id,country,vendor_identity_id,
 revision,status,verified FROM supply.vendor_applications;
GRANT USAGE ON SCHEMA supply TO planext4u_admin_runtime,planext4u_commerce_runtime;
GRANT SELECT ON supply.geographic_vendor_authority TO planext4u_admin_runtime,planext4u_commerce_runtime;
CREATE FUNCTION supply.lock_geographic_vendor_mutation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 PERFORM pg_advisory_xact_lock(hashtextextended('commercialgeo:'||OLD.tenant_id::text,0));
 IF TG_OP='UPDATE' AND NEW.tenant_id<>OLD.tenant_id THEN RAISE EXCEPTION 'vendor tenant is immutable'; END IF;
 IF TG_OP='DELETE' THEN RETURN OLD; END IF; RETURN NEW;
END $$;
CREATE TRIGGER geographic_vendor_mutation BEFORE UPDATE OR DELETE ON supply.vendor_applications
 FOR EACH ROW EXECUTE FUNCTION supply.lock_geographic_vendor_mutation();
RESET ROLE;
