SET ROLE planext4u_ordering_owner;
LOCK TABLE ordering.carrier_consignment_verified_observations IN ACCESS EXCLUSIVE MODE;
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM ordering.carrier_consignment_verified_observations) THEN
        RAISE EXCEPTION 'cannot discard independently verified carrier observations';
    END IF;
END $$;

CREATE OR REPLACE FUNCTION ordering.lock_verified_carrier_binding_source(
    p_tenant uuid,p_country text,p_customer uuid,p_vendor uuid,p_order uuid,p_shipment uuid,
    p_revision bigint,p_authority text,p_generation uuid,p_consignment text
) RETURNS TABLE(payment_id uuid,method text,currency text,total_minor bigint,checkout_reference text,approval_sha256 text,
    approval_id uuid,approved_at timestamptz,expires_at timestamptz,ready_state_sha256 text)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    RETURN QUERY SELECT f.payment_id,f.method,f.currency,f.total_minor,f.checkout_reference,f.approval_sha256,
        a.id,a.approved_at,a.expires_at,ordering.carrier_ready_state_sha256(o.checkout_snapshot,
            CASE WHEN p_shipment IS NULL THEN o.state_snapshot ELSE s.state_snapshot END)
    FROM ordering.verify_carrier_product_custody(p_tenant,p_country,p_customer,p_vendor,p_order,p_shipment,p_revision,
        p_authority,p_generation,p_consignment) f
    JOIN ordering.carrier_product_custody_authorizations a ON
        (a.tenant_id,a.country,a.customer_identity_id,a.vendor_identity_id,a.order_id,a.ordering_revision,
         a.authority_id,a.generation_id,a.consignment_reference)
        =(p_tenant,p_country,p_customer,p_vendor,p_order,p_revision,p_authority,p_generation,p_consignment)
        AND a.shipment_id IS NOT DISTINCT FROM p_shipment
    JOIN ordering.orders o ON o.id=p_order
    LEFT JOIN ordering.shipments s ON s.id=p_shipment;
END $$;

CREATE OR REPLACE FUNCTION ordering.find_approved_vendor_carrier_consignment(
    p_tenant uuid,p_country text,p_vendor uuid,p_order uuid,p_shipment uuid,p_revision bigint,p_approval uuid
) RETURNS TABLE(customer_identity_id uuid,authority_id text,generation_id uuid,consignment_reference text)
LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT a.customer_identity_id,a.authority_id,a.generation_id,a.consignment_reference
    FROM ordering.carrier_product_custody_authorizations a
    WHERE (a.id,a.tenant_id,a.country,a.vendor_identity_id,a.order_id,a.ordering_revision)
        =(p_approval,p_tenant,p_country,p_vendor,p_order,p_revision) AND a.shipment_id IS NOT DISTINCT FROM p_shipment
$$;

DROP TRIGGER carrier_consignment_verified_reservation_guard ON ordering.carrier_consignment_evidence_reservations;
DROP FUNCTION ordering.guard_carrier_consignment_reservation_observation();
ALTER TABLE ordering.carrier_consignment_evidence_reservations DROP COLUMN verified_observation_id;
DROP FUNCTION ordering.lock_verified_carrier_consignment_observation(uuid,uuid,text,uuid,uuid,uuid,uuid,bigint,text,uuid,text,text,text);
DROP FUNCTION ordering.record_verified_carrier_consignment_observation(uuid,text,uuid,uuid,uuid,uuid,bigint,text,uuid,text,text,text,text,text,timestamptz,timestamptz);
DROP TABLE ordering.carrier_consignment_verified_observations;
REVOKE USAGE ON SCHEMA ordering FROM planext4u_carrier_consignment_verifier_runtime;
RESET ROLE;
