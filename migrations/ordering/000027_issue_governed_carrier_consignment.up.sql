SET ROLE planext4u_ordering_owner;

CREATE FUNCTION ordering.issue_current_carrier_consignment(
    p_tenant uuid,p_country text,p_order uuid,p_change text,p_requester uuid,p_approver uuid
) RETURNS uuid LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    terms jsonb;
    customer uuid;
    vendor uuid;
    shipment uuid;
    revision bigint;
    authority text;
    generation uuid;
    consignment text;
    provider_record text;
    verification_key text;
    observation record;
    source record;
    reserved uuid;
    approval uuid;
    approved_at timestamptz;
BEGIN
    terms:=admin.current_carrier_consignment_decision(p_tenant,p_country,p_order,p_change,p_requester,p_approver);
    IF terms IS NULL THEN
        RAISE insufficient_privilege USING MESSAGE='current independent carrier decision is required';
    END IF;
    customer:=(terms->>'customer_id')::uuid;
    vendor:=(terms->>'vendor_id')::uuid;
    shipment:=NULLIF(terms->>'shipment_id','')::uuid;
    revision:=(terms->>'ordering_revision')::bigint;
    authority:=terms->>'authority_id';
    generation:=(terms->>'generation_id')::uuid;
    consignment:=terms->>'consignment_reference';
    provider_record:=terms->>'provider_record_sha256';
    verification_key:=terms->>'verification_key_sha256';

    IF NOT supply.lock_approved_carrier_vendor(p_tenant,p_country,vendor) THEN
        RAISE no_data_found USING MESSAGE='current carrier vendor authority is required';
    END IF;
    SELECT o.* INTO observation FROM ordering.lock_verified_carrier_consignment_observation(NULL,p_tenant,p_country,
        customer,vendor,p_order,shipment,revision,authority,generation,consignment,provider_record,verification_key) o;
    IF NOT FOUND THEN
        RAISE no_data_found USING MESSAGE='current verified carrier observation is required';
    END IF;
    IF NOT pg_try_advisory_xact_lock(hashtextextended('franchise:'||p_tenant::text||':'||p_country,0)) THEN
        RAISE serialization_failure USING MESSAGE='carrier order source is busy';
    END IF;

    INSERT INTO ordering.carrier_consignment_evidence_reservations(tenant_id,country,customer_identity_id,vendor_identity_id,
        order_id,shipment_id,ordering_revision,authority_id,generation_id,consignment_reference,evidence_reference,
        provider_record_sha256,attestation_sha256,verification_key_sha256,issued_at,expires_at,verified_observation_id)
    VALUES(p_tenant,p_country,customer,vendor,p_order,shipment,revision,authority,generation,consignment,
        observation.evidence_reference,provider_record,observation.attestation_sha256,verification_key,
        observation.issued_at,observation.expires_at,observation.observation_id)
    RETURNING id INTO reserved;
    approval:=gen_random_uuid();
    approved_at:=clock_timestamp();
    IF approved_at>=observation.expires_at THEN
        RAISE no_data_found USING MESSAGE='carrier observation expired before approval';
    END IF;
    INSERT INTO ordering.carrier_product_custody_authorizations(id,tenant_id,country,customer_identity_id,vendor_identity_id,
        order_id,shipment_id,ordering_revision,authority_id,generation_id,consignment_reference,approved_by,attestation_sha256,approved_at,expires_at)
    VALUES(approval,p_tenant,p_country,customer,vendor,p_order,shipment,revision,authority,generation,consignment,p_approver,
        observation.attestation_sha256,approved_at,observation.expires_at);
    INSERT INTO ordering.carrier_consignment_governance_receipts(change_id,reservation_id,approval_id,requested_by,approved_by)
    VALUES(p_change,reserved,approval,p_requester,p_approver);

    SELECT p.* INTO source FROM ordering.lock_verified_carrier_binding_source(p_tenant,p_country,customer,vendor,p_order,shipment,
        revision,authority,generation,consignment) p WHERE p.approval_id=approval;
    IF NOT FOUND THEN
        RAISE no_data_found USING MESSAGE='exact current carrier checkout source is required';
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM payment.verify_carrier_prepaid_product_capture(p_tenant,p_country,customer,source.payment_id,
            source.checkout_reference,source.method,source.total_minor,source.currency)
    ) THEN
        RAISE no_data_found USING MESSAGE='exact settled carrier checkout capture is required';
    END IF;
    RETURN approval;
END $$;
REVOKE ALL ON FUNCTION ordering.issue_current_carrier_consignment(uuid,text,uuid,text,uuid,uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION ordering.issue_current_carrier_consignment(uuid,text,uuid,text,uuid,uuid) TO planext4u_admin_runtime;

RESET ROLE;
