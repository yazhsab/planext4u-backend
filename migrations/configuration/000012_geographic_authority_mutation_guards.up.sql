SET ROLE planext4u_configuration_owner;
CREATE FUNCTION configuration.lock_canonical_geography_mutation() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog AS $$
DECLARE tenant text;
BEGIN
 IF TG_OP='INSERT' THEN tenant=NEW.tenant_id::text;ELSE tenant=OLD.tenant_id::text;END IF;
 IF TG_OP='UPDATE' AND(NEW.tenant_id<>OLD.tenant_id OR NEW.country IS DISTINCT FROM OLD.country) THEN RAISE EXCEPTION 'canonical geographic scope is immutable';END IF;
 PERFORM pg_advisory_xact_lock(hashtextextended('organization:'||tenant,0));
 IF TG_OP='DELETE' THEN RETURN OLD;END IF;RETURN NEW;
END $$;
CREATE FUNCTION configuration.lock_commercial_geography_mutation() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog AS $$
DECLARE tenant text;
BEGIN
 IF TG_OP='INSERT' THEN tenant=NEW.tenant_id::text;ELSE tenant=OLD.tenant_id::text;END IF;
 IF TG_OP='UPDATE' AND(NEW.tenant_id<>OLD.tenant_id OR NEW.country IS DISTINCT FROM OLD.country) THEN RAISE EXCEPTION 'commercial geographic scope is immutable';END IF;
 PERFORM pg_advisory_xact_lock_shared(hashtextextended('organization:'||tenant,0));
 PERFORM pg_advisory_xact_lock(hashtextextended('commercialgeo:'||tenant,0));
 IF TG_OP='DELETE' THEN RETURN OLD;END IF;RETURN NEW;
END $$;
CREATE TRIGGER canonical_geography_mutation BEFORE INSERT OR UPDATE OR DELETE ON configuration.geography_nodes FOR EACH ROW EXECUTE FUNCTION configuration.lock_canonical_geography_mutation();
CREATE TRIGGER canonical_postal_mutation BEFORE INSERT OR UPDATE OR DELETE ON configuration.geography_postal_codes FOR EACH ROW EXECUTE FUNCTION configuration.lock_canonical_geography_mutation();
CREATE TRIGGER commercial_reach_mutation BEFORE INSERT OR UPDATE OR DELETE ON configuration.vendor_geographic_reach FOR EACH ROW EXECUTE FUNCTION configuration.lock_commercial_geography_mutation();
CREATE TRIGGER commercial_delivery_mutation BEFORE INSERT OR UPDATE OR DELETE ON configuration.delivery_geographic_locations FOR EACH ROW EXECUTE FUNCTION configuration.lock_commercial_geography_mutation();
CREATE TRIGGER district_area_mutation BEFORE INSERT OR UPDATE OR DELETE ON configuration.geography_areas FOR EACH ROW EXECUTE FUNCTION configuration.lock_commercial_geography_mutation();
CREATE TRIGGER district_assignment_mutation BEFORE INSERT OR UPDATE OR DELETE ON configuration.city_district_assignments FOR EACH ROW EXECUTE FUNCTION configuration.lock_commercial_geography_mutation();
COMMENT ON FUNCTION configuration.lock_commercial_geography_mutation() IS 'Service and direct SQL writers share organization then commercialgeo locks; scope cannot change under an already acquired old-tenant lock.';
RESET ROLE;
