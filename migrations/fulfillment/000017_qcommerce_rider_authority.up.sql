SET ROLE planext4u_fulfillment_owner;
CREATE VIEW fulfillment.qcommerce_rider_authority AS SELECT tenant_id,country,rider_identity_id,revision,status,bank_status,zones
 FROM fulfillment.rider_profiles;
GRANT USAGE ON SCHEMA fulfillment TO planext4u_admin_runtime,planext4u_commerce_runtime;
GRANT SELECT ON fulfillment.qcommerce_rider_authority TO planext4u_admin_runtime,planext4u_commerce_runtime,planext4u_fulfillment_runtime;
CREATE FUNCTION fulfillment.lock_qcommerce_rider_mutation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 PERFORM pg_advisory_xact_lock(hashtextextended('qcommerce:'||OLD.tenant_id::text,0));
 IF TG_OP='UPDATE' AND NEW.tenant_id<>OLD.tenant_id THEN RAISE EXCEPTION 'rider tenant is immutable'; END IF;
 IF TG_OP='DELETE' THEN RETURN OLD; END IF; RETURN NEW;
END $$;
CREATE TRIGGER qcommerce_rider_mutation BEFORE UPDATE OR DELETE ON fulfillment.rider_profiles FOR EACH ROW
 EXECUTE FUNCTION fulfillment.lock_qcommerce_rider_mutation();
RESET ROLE;
