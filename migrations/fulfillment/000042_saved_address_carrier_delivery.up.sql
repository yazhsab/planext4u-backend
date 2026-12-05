SET ROLE planext4u_fulfillment_owner;

-- Historical privacy proof, separate from permission to perform new carrier
-- work. Expiring or rotating a provider generation must not erase old facts.
CREATE FUNCTION fulfillment.saved_address_carrier_delivery_ready()
RETURNS boolean LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT NOT EXISTS (
        SELECT 1 FROM (VALUES
            ('product_delivery_custody','product_delivery_custody_immutable','reject_carrier_product_history_mutation'),
            ('product_delivery_custody','product_delivery_custody_no_truncate','reject_carrier_product_history_mutation'),
            ('carrier_product_bindings','carrier_product_bindings_immutable','reject_carrier_product_history_mutation'),
            ('carrier_product_bindings','carrier_product_bindings_no_truncate','reject_carrier_product_history_mutation'),
            ('carrier_product_events','carrier_product_events_immutable','reject_carrier_product_history_mutation'),
            ('carrier_product_events','carrier_product_events_no_truncate','reject_carrier_product_history_mutation'),
            ('carrier_signed_delivery_attestations','carrier_signed_delivery_attestation_immutable','reject_carrier_product_history_mutation'),
            ('carrier_product_binding_authorizations','carrier_product_binding_authorization_immutable','reject_carrier_product_history_mutation'),
            ('carrier_product_bindings','carrier_product_binding_fence','enforce_carrier_product_order_fence'),
            ('delivery_tasks','carrier_product_task_fence','enforce_carrier_product_order_fence'),
            ('carrier_product_events','carrier_product_event_fence','enforce_carrier_product_event'),
            ('carrier_product_events','carrier_isolated_event_writer','require_isolated_carrier_event_writer')
        ) AS required(table_name,trigger_name,function_name)
        WHERE NOT EXISTS (
            SELECT 1 FROM pg_trigger t
            WHERE t.tgrelid=to_regclass('fulfillment.'||required.table_name)
                AND t.tgname=required.trigger_name AND t.tgenabled='A' AND NOT t.tgisinternal
                AND t.tgfoid=to_regprocedure('fulfillment.'||required.function_name||'()')
        )
    );
$$;
REVOKE ALL ON FUNCTION fulfillment.saved_address_carrier_delivery_ready() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION fulfillment.saved_address_carrier_delivery_ready() TO planext4u_commerce_owner;

CREATE FUNCTION fulfillment.saved_address_carrier_delivery_fingerprint(
    p_tenant uuid,p_country text,p_customer uuid,p_order uuid,p_payment uuid,
    p_method text,p_minor bigint,p_currency text,p_reference text,p_deliveries jsonb,p_cutoff timestamptz
) RETURNS text LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog SET TimeZone='UTC' AS $$
DECLARE
    expected integer;
    actual integer;
    source jsonb;
    binding fulfillment.carrier_product_bindings%ROWTYPE;
    binding_auth fulfillment.carrier_product_binding_authorizations%ROWTYPE;
    generation fulfillment.carrier_product_authority_generations%ROWTYPE;
    delivered fulfillment.carrier_product_events%ROWTYPE;
    attestation fulfillment.carrier_signed_delivery_attestations%ROWTYPE;
    history jsonb;
    stages text[];
    valid boolean;
    closure jsonb:='[]';
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
        OR p_country IS DISTINCT FROM 'IN' OR p_currency IS DISTINCT FROM 'INR'
        OR ('00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[p_tenant,p_customer,p_order,p_payment])) IS NOT TRUE
        OR (p_minor BETWEEN 0 AND 9007199254740991
            AND (p_minor=0 AND p_method='WALLET' OR p_minor>0 AND p_method='RAZORPAY')) IS NOT TRUE
        OR (p_reference ~ '^checkout-[a-f0-9]{16}$') IS NOT TRUE
        OR (isfinite(p_cutoff) AND p_cutoff<=clock_timestamp()) IS NOT TRUE
        OR jsonb_typeof(p_deliveries) IS DISTINCT FROM 'array'
        OR NOT fulfillment.saved_address_carrier_delivery_ready()
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('saved-address-carrier-closure-v1',0))
    THEN RETURN NULL; END IF;
    expected:=jsonb_array_length(p_deliveries);
    IF expected NOT BETWEEN 1 AND 250
        OR NOT pg_try_advisory_xact_lock(hashtextextended(
            'saved-address-delivery:'||p_tenant::text||':'||p_country||':'||p_order::text,0))
        OR NOT EXISTS (SELECT 1 FROM fulfillment.product_delivery_custody c
            WHERE (c.tenant_id,c.country,c.order_id,c.family)=(p_tenant,p_country,p_order,'CARRIER'))
        OR EXISTS (SELECT 1 FROM fulfillment.delivery_tasks d
            WHERE (d.tenant_id,d.country,d.order_id,d.order_type)=(p_tenant,p_country::char(2),p_order,'PRODUCT'))
    THEN RETURN NULL; END IF;
    SELECT count(*) INTO actual FROM (SELECT 1 FROM fulfillment.carrier_product_bindings b
        WHERE (b.tenant_id,b.country,b.order_id)=(p_tenant,p_country,p_order) LIMIT 251) entries;
    IF actual<>expected THEN RETURN NULL; END IF;

    FOR source IN SELECT value FROM jsonb_array_elements(p_deliveries) ORDER BY value->>'binding_id' LOOP
        SELECT b.* INTO binding FROM fulfillment.carrier_product_bindings b
            WHERE b.id=fulfillment.private_delivery_media_uuid(source->'binding_id')
                AND (b.tenant_id,b.country,b.customer_identity_id,b.order_id,b.payment_id,b.payment_method,
                     b.captured_minor,b.currency)=(p_tenant,p_country,p_customer,p_order,p_payment,p_method,p_minor,p_currency);
        IF NOT FOUND OR EXISTS (SELECT 1 FROM jsonb_array_elements(closure) e WHERE e->>0=binding.id::text)
            OR NOT isfinite(binding.bound_at) OR binding.bound_at>p_cutoff
            OR NOT pg_try_advisory_xact_lock(hashtextextended('carrier-product-event:'||binding.id::text,0))
        THEN RETURN NULL; END IF;
        SELECT a.* INTO binding_auth FROM fulfillment.carrier_product_binding_authorizations a WHERE a.binding_id=binding.id;
        IF NOT FOUND OR binding_auth.authorized_at<>binding.bound_at OR binding_auth.checkout_reference<>p_reference
            OR binding_auth.funding_version NOT IN ('hosted-capture-v1','checkout-tender-v1','retained-funding-v1')
            OR (source->>'approval_sha256' ~ '^[a-f0-9]{64}$') IS NOT TRUE
            OR binding.authorization_sha256<>encode(sha256(convert_to('p4u-carrier-product-authorization-v1','UTF8')
                ||decode('00','hex')||convert_to(source->>'approval_sha256','UTF8')
                ||decode('00','hex')||convert_to(binding_auth.capture_sha256,'UTF8')),'hex')
        THEN RETURN NULL; END IF;
        SELECT g.* INTO generation FROM fulfillment.carrier_product_authority_generations g
            WHERE (g.tenant_id,g.country,g.authority_id,g.generation_id)
                =(p_tenant,p_country,binding.authority_id,binding.generation_id) FOR SHARE NOWAIT;
        IF NOT FOUND OR binding.bound_at<generation.activated_at OR binding.bound_at>=generation.expires_at
        THEN RETURN NULL; END IF;
        SELECT e.* INTO delivered FROM fulfillment.carrier_product_events e
            WHERE e.binding_id=binding.id ORDER BY e.sequence DESC LIMIT 1;
        IF NOT FOUND OR delivered.stage<>'DELIVERED' THEN RETURN NULL; END IF;
        SELECT a.* INTO attestation FROM fulfillment.carrier_signed_delivery_attestations a
            WHERE (a.binding_id,a.event_sequence)=(binding.id,delivered.sequence);
        IF NOT FOUND OR NOT isfinite(attestation.signed_at) OR NOT isfinite(attestation.attested_at)
            OR attestation.signed_at<>delivered.issued_at OR attestation.attested_at<delivered.observed_at
            OR attestation.attested_at>p_cutoff OR attestation.attested_at>=generation.expires_at
            OR (generation.revoked_at IS NOT NULL AND generation.revoked_at<=attestation.attested_at)
        THEN RETURN NULL; END IF;

        -- Exact comparison also rejects extra fields, missing null shipment IDs,
        -- incorrectly typed revisions and alternate textual timestamp encodings.
        IF source IS DISTINCT FROM jsonb_build_object('binding_id',binding.id,'shipment_id',binding.shipment_id,
            'vendor_id',binding.vendor_identity_id,'event_id',delivered.event_id,'approval_id',binding_auth.approval_id,
            'original_revision',binding.ordering_revision,'authorization_sha256',binding.authorization_sha256,
            'body_sha256',delivered.body_sha256,'proof_sha256',delivered.proof_sha256,
            'occurred_at',delivered.occurred_at,'funding_version',binding_auth.funding_version,
            'approval_sha256',source->>'approval_sha256')
        THEN RETURN NULL; END IF;

        SELECT jsonb_agg(jsonb_build_array(e.sequence,e.stage,e.event_id,e.body_sha256,e.proof_reference,e.proof_sha256,
                extract(epoch FROM e.occurred_at),extract(epoch FROM e.issued_at),extract(epoch FROM e.observed_at)) ORDER BY e.sequence),
            array_agg(e.stage ORDER BY e.sequence),
            count(*) IN (2,3) AND bool_and(e.sequence=e.ordinal AND e.authority_id=binding.authority_id
                AND e.generation_id=binding.generation_id AND isfinite(e.occurred_at) AND isfinite(e.issued_at)
                AND isfinite(e.observed_at) AND e.occurred_at>=COALESCE(e.previous_occurred,binding.bound_at)
                AND e.observed_at>=COALESCE(e.previous_observed,binding.bound_at)
                AND e.occurred_at<=e.issued_at AND e.issued_at BETWEEN e.observed_at-interval '5 minutes' AND e.observed_at+interval '30 seconds'
                AND e.observed_at<=attestation.attested_at)
        INTO history,stages,valid
        FROM (SELECT e.*,row_number() OVER (ORDER BY e.sequence) AS ordinal,
                lag(e.occurred_at) OVER (ORDER BY e.sequence) AS previous_occurred,
                lag(e.observed_at) OVER (ORDER BY e.sequence) AS previous_observed
            FROM fulfillment.carrier_product_events e WHERE e.binding_id=binding.id ORDER BY e.sequence LIMIT 251) e;
        IF valid IS NOT TRUE OR (stages=ARRAY['CUSTODY_ACCEPTED','DELIVERED']
            OR stages=ARRAY['CUSTODY_ACCEPTED','IN_TRANSIT','DELIVERED']) IS NOT TRUE
        THEN RETURN NULL; END IF;
        -- Keep the format independent of later additive table columns and of
        -- the restoring operator's session timezone.
        closure:=closure||jsonb_build_array(jsonb_build_array(binding.id,
            jsonb_build_array(binding.tenant_id,binding.country,binding.customer_identity_id,binding.vendor_identity_id,
                binding.order_id,binding.shipment_id,binding.ordering_revision,binding.authority_id,binding.generation_id,
                binding.consignment_reference,binding.payment_id,binding.payment_method,binding.captured_minor,
                binding.currency,binding.authorization_sha256,extract(epoch FROM binding.bound_at)),
            jsonb_build_array(binding_auth.approval_id,binding_auth.ready_state_sha256,binding_auth.capture_sha256,
                binding_auth.checkout_reference,extract(epoch FROM binding_auth.authorized_at),binding_auth.funding_version),history,
            extract(epoch FROM attestation.signed_at),extract(epoch FROM attestation.attested_at),attestation.authenticator_sha256));
    END LOOP;
    RETURN encode(sha256(convert_to(jsonb_build_array('saved-address-carrier-delivery-v1',p_tenant,p_country,p_customer,
        p_order,p_payment,p_method,p_minor,p_currency,p_reference,closure)::text,'UTF8')),'hex');
EXCEPTION WHEN lock_not_available THEN RETURN NULL;
END $$;
REVOKE ALL ON FUNCTION fulfillment.saved_address_carrier_delivery_fingerprint(uuid,text,uuid,uuid,uuid,text,bigint,text,text,jsonb,timestamptz) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION fulfillment.saved_address_carrier_delivery_fingerprint(uuid,text,uuid,uuid,uuid,text,bigint,text,text,jsonb,timestamptz)
    TO planext4u_commerce_owner;
RESET ROLE;
