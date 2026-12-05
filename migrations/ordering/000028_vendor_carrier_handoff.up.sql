SET ROLE planext4u_ordering_owner;

CREATE OR REPLACE FUNCTION ordering.find_approved_vendor_carrier_consignment(
    p_tenant uuid,p_country text,p_vendor uuid,p_order uuid,p_shipment uuid,p_revision bigint,p_approval uuid
) RETURNS TABLE(customer_identity_id uuid,authority_id text,generation_id uuid,consignment_reference text)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF NOT supply.lock_approved_carrier_vendor(p_tenant,p_country,p_vendor) THEN RETURN; END IF;
    RETURN QUERY SELECT a.customer_identity_id,a.authority_id,a.generation_id,a.consignment_reference
    FROM ordering.carrier_product_custody_authorizations a
    JOIN ordering.carrier_consignment_governance_receipts g ON g.approval_id=a.id
    JOIN ordering.carrier_consignment_evidence_reservations r ON r.id=g.reservation_id
    JOIN ordering.carrier_consignment_verified_observations v ON v.id=r.verified_observation_id
    WHERE (a.id,a.tenant_id,a.country,a.vendor_identity_id,a.order_id,a.ordering_revision)
        =(p_approval,p_tenant,p_country,p_vendor,p_order,p_revision) AND a.shipment_id IS NOT DISTINCT FROM p_shipment;
END $$;

CREATE FUNCTION ordering.read_vendor_carrier_handoff(
    p_tenant uuid,p_country text,p_vendor uuid,p_order uuid,p_shipment uuid,p_revision bigint
) RETURNS TABLE(approval_id uuid,expires_at timestamptz,binding_id uuid,bound_at timestamptz,authority_id text,generation_id uuid)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    approved ordering.carrier_product_custody_authorizations%ROWTYPE;
    bound record;
    source record;
BEGIN
    IF NOT supply.lock_approved_carrier_vendor(p_tenant,p_country,p_vendor) THEN RETURN; END IF;
    SELECT a.* INTO approved
    FROM ordering.carrier_product_custody_authorizations a
    JOIN ordering.carrier_consignment_governance_receipts g ON g.approval_id=a.id
    JOIN ordering.carrier_consignment_evidence_reservations r ON r.id=g.reservation_id
    JOIN ordering.carrier_consignment_verified_observations v ON v.id=r.verified_observation_id
    WHERE (a.tenant_id,a.country,a.vendor_identity_id,a.order_id,a.ordering_revision)=(p_tenant,p_country,p_vendor,p_order,p_revision)
      AND a.shipment_id IS NOT DISTINCT FROM p_shipment;
    IF NOT FOUND THEN RETURN; END IF;
    IF NOT fulfillment.carrier_product_generation_active(p_tenant,p_country,approved.authority_id,approved.generation_id)
    THEN RETURN; END IF;
    SELECT b.* INTO bound FROM fulfillment.read_vendor_carrier_binding(p_tenant,p_country,p_vendor,p_order,p_shipment,p_revision,approved.id) b;
    IF FOUND THEN
        RETURN QUERY SELECT approved.id,approved.expires_at,bound.binding_id,bound.bound_at,approved.authority_id,approved.generation_id;
        RETURN;
    END IF;
    SELECT p.* INTO source FROM ordering.lock_verified_carrier_binding_source(p_tenant,p_country,approved.customer_identity_id,p_vendor,p_order,
        p_shipment,p_revision,approved.authority_id,approved.generation_id,approved.consignment_reference) p WHERE p.approval_id=approved.id;
    IF NOT FOUND THEN RETURN; END IF;
    IF NOT EXISTS (SELECT 1 FROM payment.verify_carrier_prepaid_product_capture(p_tenant,p_country,approved.customer_identity_id,
        source.payment_id,source.checkout_reference,source.method,source.total_minor,source.currency)) THEN RETURN; END IF;
    RETURN QUERY SELECT approved.id,approved.expires_at,NULL::uuid,NULL::timestamptz,approved.authority_id,approved.generation_id;
EXCEPTION WHEN lock_not_available OR serialization_failure THEN
    RAISE serialization_failure USING MESSAGE='carrier handoff source is busy';
END $$;
REVOKE ALL ON FUNCTION ordering.read_vendor_carrier_handoff(uuid,text,uuid,uuid,uuid,bigint) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION ordering.read_vendor_carrier_handoff(uuid,text,uuid,uuid,uuid,bigint) TO planext4u_ordering_runtime;

RESET ROLE;
