SET ROLE planext4u_fulfillment_owner;

LOCK TABLE fulfillment.carrier_product_bindings, fulfillment.carrier_product_binding_authorizations,
    fulfillment.carrier_product_events, fulfillment.product_delivery_custody IN SHARE ROW EXCLUSIVE MODE;
DO $$ BEGIN
    IF EXISTS (
        SELECT 1 FROM fulfillment.carrier_product_bindings b
        LEFT JOIN fulfillment.carrier_product_binding_authorizations a
            ON a.binding_id=b.id AND a.authorized_at=b.bound_at
        WHERE a.binding_id IS NULL
    ) OR EXISTS (
        SELECT 1 FROM fulfillment.product_delivery_custody c WHERE c.family='CARRIER' AND NOT EXISTS (
            SELECT 1 FROM fulfillment.carrier_product_bindings b
            WHERE (b.tenant_id,b.country,b.order_id)=(c.tenant_id,c.country,c.order_id)
        )
    ) THEN
        RAISE EXCEPTION 'cannot enable carrier writer boundary with unverified custody';
    END IF;
END $$;

CREATE FUNCTION fulfillment.require_authorized_carrier_binding_writer() RETURNS trigger
LANGUAGE plpgsql SECURITY INVOKER SET search_path=pg_catalog AS $$
BEGIN
    IF current_user<>'planext4u_fulfillment_owner' THEN
        RAISE insufficient_privilege USING MESSAGE='carrier binding owner authority is required';
    END IF;
    RETURN NEW;
END $$;
REVOKE ALL ON FUNCTION fulfillment.require_authorized_carrier_binding_writer() FROM PUBLIC;
CREATE TRIGGER carrier_authorized_binding_writer BEFORE INSERT ON fulfillment.carrier_product_bindings
    FOR EACH ROW EXECUTE FUNCTION fulfillment.require_authorized_carrier_binding_writer();
ALTER TABLE fulfillment.carrier_product_bindings ENABLE ALWAYS TRIGGER carrier_authorized_binding_writer;

REVOKE INSERT ON fulfillment.carrier_product_bindings, fulfillment.carrier_product_events
    FROM planext4u_fulfillment_runtime;
REVOKE EXECUTE ON FUNCTION fulfillment.attest_signed_carrier_product_delivery(uuid,text,uuid,text,uuid,text,text,bigint,timestamptz,timestamptz,text,text,text,text)
    FROM planext4u_carrier_callback_runtime;

RESET ROLE;
