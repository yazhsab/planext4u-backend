SET ROLE planext4u_fulfillment_owner;

CREATE INDEX saved_address_product_delivery_history ON fulfillment.delivery_tasks(tenant_id,country,order_id)
    WHERE order_type='PRODUCT';

CREATE FUNCTION fulfillment.fence_saved_address_delivery_mutation()
RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog AS $$
DECLARE t uuid; c text; order_ref uuid;
BEGIN
    IF TG_TABLE_NAME='delivery_tasks' THEN
        IF TG_OP='UPDATE' AND (OLD.tenant_id,OLD.country,OLD.order_id,OLD.order_type) IS DISTINCT FROM
            (NEW.tenant_id,NEW.country,NEW.order_id,NEW.order_type) THEN RAISE EXCEPTION 'delivery source scope is immutable'; END IF;
        IF NEW.order_type<>'PRODUCT' THEN RETURN NEW; END IF;
        t:=NEW.tenant_id; c:=NEW.country; order_ref:=NEW.order_id;
    ELSE
        SELECT d.tenant_id,d.country,d.order_id INTO t,c,order_ref FROM fulfillment.delivery_tasks d
        WHERE d.id=NEW.task_id AND d.order_type='PRODUCT';
        IF NOT FOUND THEN RETURN NEW; END IF;
    END IF;
    -- A task writer may already hold a row lock. Do not wait on erasure.
    IF NOT pg_try_advisory_xact_lock_shared(hashtextextended('saved-address-delivery:'||t::text||':'||c||':'||order_ref::text,0)) THEN
        RAISE SQLSTATE 'P4E02' USING MESSAGE='delivery update must retry';
    END IF;
    RETURN NEW;
END $$;
REVOKE ALL ON FUNCTION fulfillment.fence_saved_address_delivery_mutation() FROM PUBLIC;
CREATE TRIGGER saved_address_delivery_write_fence BEFORE INSERT OR UPDATE ON fulfillment.delivery_tasks
FOR EACH ROW EXECUTE FUNCTION fulfillment.fence_saved_address_delivery_mutation();
CREATE TRIGGER saved_address_delivery_outbox_fence BEFORE INSERT ON fulfillment.delivery_sync_outbox
FOR EACH ROW EXECUTE FUNCTION fulfillment.fence_saved_address_delivery_mutation();

CREATE FUNCTION fulfillment.saved_address_closed_deliveries(p_tenant uuid,p_country text,p_orders uuid[])
RETURNS boolean LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE order_ref uuid;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' OR p_tenant IS NULL OR p_country IS NULL
        OR p_orders IS NULL OR cardinality(p_orders) NOT BETWEEN 1 AND 250 THEN RETURN false; END IF;
    FOR order_ref IN SELECT DISTINCT id FROM unnest(p_orders) AS orders(id) ORDER BY id LOOP
        IF order_ref IS NULL OR NOT pg_try_advisory_xact_lock(hashtextextended('saved-address-delivery:'||p_tenant::text||':'||p_country||':'||order_ref::text,0)) THEN
            RETURN false;
        END IF;
    END LOOP;
    RETURN NOT EXISTS (SELECT 1 FROM fulfillment.delivery_tasks d
        WHERE d.tenant_id=p_tenant AND d.country=p_country AND d.order_type='PRODUCT' AND d.order_id=ANY(p_orders)
          AND (d.status<>'DELIVERED' OR d.delivered_at IS NULL OR EXISTS (
            SELECT 1 FROM fulfillment.delivery_sync_outbox x WHERE x.task_id=d.id AND x.completed_at IS NULL)));
END $$;
REVOKE ALL ON FUNCTION fulfillment.saved_address_closed_deliveries(uuid,text,uuid[]) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION fulfillment.saved_address_closed_deliveries(uuid,text,uuid[]) TO planext4u_commerce_owner;
RESET ROLE;
