SET ROLE planext4u_food_owner;
CREATE FUNCTION food.lock_supplier_source_mutation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 PERFORM pg_advisory_xact_lock(hashtextextended('supplier-source:'||OLD.tenant_id::text||':'||OLD.country||':FOOD:'||OLD.id::text,0));
 IF TG_OP='DELETE' THEN RETURN OLD;END IF;RETURN NEW;
END $$;
CREATE TRIGGER supplier_source_mutation BEFORE UPDATE OR DELETE ON food.orders FOR EACH ROW EXECUTE FUNCTION food.lock_supplier_source_mutation();
RESET ROLE;
