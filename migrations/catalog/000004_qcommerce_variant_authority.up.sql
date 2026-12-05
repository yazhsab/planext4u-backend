SET ROLE planext4u_catalog_owner;
CREATE VIEW catalog.qcommerce_variant_authority AS SELECT id,tenant_id,country,version,title FROM catalog.items
 WHERE kind='ITEM' AND status='PUBLISHED';
GRANT USAGE ON SCHEMA catalog TO planext4u_admin_runtime,planext4u_inventory_runtime,planext4u_commerce_runtime;
GRANT SELECT ON catalog.qcommerce_variant_authority TO planext4u_admin_runtime,planext4u_inventory_runtime,planext4u_commerce_runtime;
CREATE FUNCTION catalog.lock_qcommerce_publication_mutation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='INSERT' THEN PERFORM pg_advisory_xact_lock(hashtextextended('qcommerce:'||NEW.tenant_id::text,0)); RETURN NEW; END IF;
 PERFORM pg_advisory_xact_lock(hashtextextended('qcommerce:'||OLD.tenant_id::text,0));
 IF TG_OP='UPDATE' AND NEW.tenant_id<>OLD.tenant_id THEN RAISE EXCEPTION 'catalog tenant is immutable'; END IF;
 IF TG_OP='DELETE' THEN RETURN OLD; END IF; RETURN NEW;
END $$;
CREATE TRIGGER qcommerce_publication_mutation BEFORE INSERT OR UPDATE OR DELETE ON catalog.items FOR EACH ROW
 EXECUTE FUNCTION catalog.lock_qcommerce_publication_mutation();
RESET ROLE;
