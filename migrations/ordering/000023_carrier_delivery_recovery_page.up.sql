SET ROLE planext4u_ordering_owner;

CREATE FUNCTION ordering.carrier_delivery_recovery_page(
    p_tenant uuid,p_country text,p_authority text,p_generation uuid,p_after uuid,p_limit integer
) RETURNS TABLE(binding_id uuid,customer_identity_id uuid,vendor_identity_id uuid,order_id uuid,shipment_id uuid,
    event_id text,source_revision bigint)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    RETURN QUERY SELECT c.binding_id,CASE WHEN a.binding_id IS NULL THEN c.customer_identity_id END,
        CASE WHEN a.binding_id IS NULL THEN c.vendor_identity_id END,
        CASE WHEN a.binding_id IS NULL THEN c.order_id END,CASE WHEN a.binding_id IS NULL THEN c.shipment_id END,
        CASE WHEN a.binding_id IS NULL THEN c.event_id END,CASE WHEN a.binding_id IS NULL THEN c.source_revision END
    FROM fulfillment.carrier_delivery_recovery_candidates(p_tenant,p_country,p_authority,p_generation,p_after,p_limit) c
    LEFT JOIN ordering.carrier_delivery_acknowledgments a ON a.binding_id=c.binding_id
    ORDER BY c.binding_id;
END $$;
REVOKE ALL ON FUNCTION ordering.carrier_delivery_recovery_page(uuid,text,text,uuid,uuid,integer) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION ordering.carrier_delivery_recovery_page(uuid,text,text,uuid,uuid,integer) TO planext4u_ordering_runtime;
RESET ROLE;
