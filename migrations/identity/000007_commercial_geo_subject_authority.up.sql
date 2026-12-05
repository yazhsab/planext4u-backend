SET ROLE planext4u_identity_owner;
CREATE VIEW identity.geographic_subject_authority AS SELECT i.id,i.tenant_id,i.disabled_at,
 EXISTS(SELECT 1 FROM identity.identity_roles r WHERE r.identity_id=i.id AND r.role='VENDOR') AS is_vendor,
 EXISTS(SELECT 1 FROM identity.identity_roles r WHERE r.identity_id=i.id AND r.role='CUSTOMER') AS is_customer FROM identity.identities i;
GRANT USAGE ON SCHEMA identity TO planext4u_admin_runtime,planext4u_commerce_runtime;
GRANT SELECT ON identity.geographic_subject_authority TO planext4u_admin_runtime,planext4u_commerce_runtime;
CREATE FUNCTION identity.lock_geographic_subject_mutation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 PERFORM pg_advisory_xact_lock(hashtextextended('commercialgeo:'||OLD.tenant_id,0));
 IF TG_OP='UPDATE' AND NEW.tenant_id<>OLD.tenant_id THEN RAISE EXCEPTION 'identity tenant is immutable'; END IF;
 IF TG_OP='DELETE' THEN RETURN OLD; END IF; RETURN NEW;
END $$;
CREATE TRIGGER geographic_subject_mutation BEFORE UPDATE OR DELETE ON identity.identities
 FOR EACH ROW EXECUTE FUNCTION identity.lock_geographic_subject_mutation();
CREATE FUNCTION identity.lock_geographic_role_mutation() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE scoped_tenant text;
BEGIN
 SELECT tenant_id INTO scoped_tenant FROM identity.identities WHERE id=OLD.identity_id;
 IF scoped_tenant IS NOT NULL THEN PERFORM pg_advisory_xact_lock(hashtextextended('commercialgeo:'||scoped_tenant,0)); END IF;
 IF TG_OP='UPDATE' AND NEW.identity_id<>OLD.identity_id THEN RAISE EXCEPTION 'role identity is immutable'; END IF;
 IF TG_OP='DELETE' THEN RETURN OLD; END IF; RETURN NEW;
END $$;
CREATE TRIGGER geographic_role_mutation BEFORE UPDATE OR DELETE ON identity.identity_roles
 FOR EACH ROW EXECUTE FUNCTION identity.lock_geographic_role_mutation();
RESET ROLE;
