SET ROLE planext4u_ordering_owner;

-- Only an exact opaque approval can identify a carrier consignment. The
-- fulfillment owner independently checks validity for a fresh bind. A prior
-- stamped binding can still replay after its original approval expired.
CREATE FUNCTION ordering.find_approved_vendor_carrier_consignment(
    p_tenant uuid,p_country text,p_vendor uuid,p_order uuid,p_shipment uuid,p_revision bigint,p_approval uuid
) RETURNS TABLE(customer_identity_id uuid,authority_id text,generation_id uuid,consignment_reference text)
LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT a.customer_identity_id,a.authority_id,a.generation_id,a.consignment_reference
    FROM ordering.carrier_product_custody_authorizations a
    WHERE (a.id,a.tenant_id,a.country,a.vendor_identity_id,a.order_id,a.ordering_revision)
        =(p_approval,p_tenant,p_country,p_vendor,p_order,p_revision) AND a.shipment_id IS NOT DISTINCT FROM p_shipment
$$;
REVOKE ALL ON FUNCTION ordering.find_approved_vendor_carrier_consignment(uuid,text,uuid,uuid,uuid,bigint,uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION ordering.find_approved_vendor_carrier_consignment(uuid,text,uuid,uuid,uuid,bigint,uuid)
    TO planext4u_ordering_runtime;
RESET ROLE;
