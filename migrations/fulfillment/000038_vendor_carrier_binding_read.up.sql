SET ROLE planext4u_fulfillment_owner;

CREATE FUNCTION fulfillment.read_vendor_carrier_binding(
    p_tenant uuid,p_country text,p_vendor uuid,p_order uuid,p_shipment uuid,p_revision bigint,p_approval uuid
) RETURNS TABLE(binding_id uuid,bound_at timestamptz)
LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT b.id,b.bound_at FROM fulfillment.carrier_product_bindings b
    JOIN fulfillment.carrier_product_binding_authorizations a ON a.binding_id=b.id AND a.authorized_at=b.bound_at
    WHERE (b.tenant_id,b.country,b.vendor_identity_id,b.order_id,b.ordering_revision,a.approval_id)
        =(p_tenant,p_country,p_vendor,p_order,p_revision,p_approval)
      AND b.shipment_id IS NOT DISTINCT FROM p_shipment
      AND fulfillment.carrier_product_generation_active(b.tenant_id,b.country,b.authority_id,b.generation_id)
$$;
REVOKE ALL ON FUNCTION fulfillment.read_vendor_carrier_binding(uuid,text,uuid,uuid,uuid,bigint,uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION fulfillment.read_vendor_carrier_binding(uuid,text,uuid,uuid,uuid,bigint,uuid) TO planext4u_ordering_owner;

RESET ROLE;
