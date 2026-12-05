SET ROLE planext4u_ordering_owner;
DROP FUNCTION ordering.read_vendor_carrier_handoff(uuid,text,uuid,uuid,uuid,bigint);
CREATE OR REPLACE FUNCTION ordering.find_approved_vendor_carrier_consignment(
    p_tenant uuid,p_country text,p_vendor uuid,p_order uuid,p_shipment uuid,p_revision bigint,p_approval uuid
) RETURNS TABLE(customer_identity_id uuid,authority_id text,generation_id uuid,consignment_reference text)
LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT a.customer_identity_id,a.authority_id,a.generation_id,a.consignment_reference
    FROM ordering.carrier_product_custody_authorizations a
    JOIN ordering.carrier_consignment_governance_receipts g ON g.approval_id=a.id
    JOIN ordering.carrier_consignment_evidence_reservations r ON r.id=g.reservation_id
    JOIN ordering.carrier_consignment_verified_observations v ON v.id=r.verified_observation_id
    WHERE (a.id,a.tenant_id,a.country,a.vendor_identity_id,a.order_id,a.ordering_revision)
        =(p_approval,p_tenant,p_country,p_vendor,p_order,p_revision) AND a.shipment_id IS NOT DISTINCT FROM p_shipment
$$;
RESET ROLE;
