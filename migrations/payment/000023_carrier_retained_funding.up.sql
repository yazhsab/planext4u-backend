SET ROLE planext4u_payment_owner;

CREATE FUNCTION payment.verify_carrier_retained_product_capture(
    p_tenant uuid,p_country text,p_customer uuid,p_payment uuid,p_checkout_reference text,p_method text,p_amount bigint,p_currency text,p_refunds jsonb
) RETURNS TABLE(state text,capture_sha256 text) LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE refund record; refund_total numeric:=0; zero_byte bytea:=decode('00','hex');
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
       OR ('00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[p_tenant,p_customer,p_payment])) IS NOT TRUE
       OR (p_checkout_reference ~ '^checkout-[a-f0-9]{16}$') IS NOT TRUE
       OR (p_amount BETWEEN 1 AND 9007199254740991) IS NOT TRUE
       OR (p_country='IN' AND p_method='RAZORPAY' AND p_currency='INR') IS NOT TRUE
       OR NOT pg_try_advisory_xact_lock(hashtextextended('franchise:'||p_tenant::text||':'||p_country,0))
    THEN RETURN; END IF;

    IF jsonb_typeof(p_refunds) IS DISTINCT FROM 'array' THEN RETURN; END IF;
    IF jsonb_array_length(p_refunds)>1250 OR EXISTS (SELECT 1 FROM jsonb_array_elements(p_refunds) x
        WHERE (jsonb_typeof(x)='object' AND x->>'key' ~ '^[A-Za-z0-9._:-]{1,128}$'
            AND jsonb_typeof(x->'minor')='number' AND x->>'minor' ~ '^[1-9][0-9]{0,15}$'
            AND (x->>'minor')::numeric<=9007199254740991 AND jsonb_typeof(x->'reason')='string') IS NOT TRUE)
        OR (SELECT count(DISTINCT x->>'key') FROM jsonb_array_elements(p_refunds) x)<>jsonb_array_length(p_refunds)
    THEN RETURN; END IF;
    SELECT COALESCE(sum((x->>'minor')::numeric),0) INTO refund_total FROM jsonb_array_elements(p_refunds) x;
    IF refund_total>p_amount OR (SELECT count(*) FROM payment.refund_allocations WHERE payment_id=p_payment)<>jsonb_array_length(p_refunds)
    THEN RETURN; END IF;
    FOR refund IN SELECT x->>'key' AS key,(x->>'minor')::bigint AS minor,x->>'reason' AS reason FROM jsonb_array_elements(p_refunds) x LOOP
        IF NOT EXISTS (SELECT 1 FROM payment.refund_allocations r JOIN payment.payments p ON p.id=r.payment_id
            WHERE r.payment_id=p_payment AND (r.tenant_id,r.country,r.customer_identity_id)=(p_tenant,p_country::char(2),p_customer)
            AND r.allocation_id=refund.key AND r.amount_minor=refund.minor AND r.currency=p_currency
            AND r.status='REFUNDED' AND r.provider_refund_reference ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'
            AND r.request_fingerprint=encode(sha256(convert_to('allocation-refund','UTF8')||zero_byte||convert_to(p_payment::text,'UTF8')
                ||zero_byte||convert_to(refund.key,'UTF8')||zero_byte||convert_to(refund.minor::text,'UTF8')
                ||zero_byte||convert_to(p_currency,'UTF8')||zero_byte||convert_to(refund.reason,'UTF8')),'hex')
            AND isfinite(r.created_at) AND isfinite(r.updated_at) AND r.created_at>=p.created_at
            AND r.updated_at BETWEEN r.created_at AND clock_timestamp()) THEN RETURN; END IF;
    END LOOP;
    RETURN QUERY SELECT 'CAPTURED'::text,
        encode(sha256(convert_to(jsonb_build_array('carrier-product-payment-capture-v1',p.id,p.tenant_id,p.country,p.customer_identity_id,
            p.order_reference,p.idempotency_key,p.request_fingerprint,p.method,p.amount_minor,p.currency,extract(epoch FROM p.created_at),
            extract(epoch FROM i.expires_at),e.source,e.provider_event_id,e.source_sha256,e.provider_reference,
            e.provider_transaction_reference,extract(epoch FROM e.observed_at))::text,'UTF8')),'hex')
    FROM payment.payments p
    JOIN payment.command_records c ON (c.tenant_id,c.country,c.customer_identity_id,c.idempotency_key,c.payment_id,c.request_fingerprint)
        =(p.tenant_id,p.country,p.customer_identity_id,p.idempotency_key,p.id,p.request_fingerprint)
    JOIN payment.initialization_authorizations i ON i.payment_id=p.id
    JOIN payment.hosted_capture_evidence e ON (e.payment_id,e.tenant_id,e.country,e.customer_identity_id,e.provider,e.provider_reference,
        e.provider_transaction_reference,e.amount_minor,e.currency)=(p.id,p.tenant_id,p.country,p.customer_identity_id,p.method,
        p.provider_reference,p.provider_transaction_reference,p.amount_minor,p.currency)
    JOIN payment.outcome_deliveries o ON (o.payment_id,o.tenant_id,o.country,o.customer_identity_id)=(p.id,p.tenant_id,p.country,p.customer_identity_id)
    WHERE (p.id,p.tenant_id,p.country,p.customer_identity_id,p.order_reference,p.method,p.amount_minor,p.currency)
        =(p_payment,p_tenant,p_country::char(2),p_customer,p_checkout_reference,p_method,p_amount,p_currency::char(3))
        AND p.idempotency_key ~ '^place-payment-[a-f0-9]{16}$' AND p.request_fingerprint ~ '^[a-f0-9]{64}$'
        AND ((p.status IN ('CAPTURED','RECONCILED') AND p.refund_amount_minor IS NULL AND refund_total<p.amount_minor)
            OR (p.status='REFUNDED' AND p.refund_amount_minor=p.amount_minor AND refund_total=p.amount_minor)) AND p.operation_state='READY'
        AND p.provider_refund_reference IS NULL AND p.cod_collected_minor=0 AND p.cod_cancelled_minor=0
        AND isfinite(p.created_at) AND isfinite(i.expires_at) AND i.expires_at>p.created_at
        AND isfinite(c.created_at) AND c.created_at BETWEEN p.created_at AND e.observed_at
        AND e.observed_at BETWEEN p.created_at AND o.updated_at
        AND isfinite(p.updated_at) AND p.updated_at BETWEEN p.created_at AND clock_timestamp()
        AND isfinite(o.updated_at) AND o.updated_at<=clock_timestamp()
        AND o.acknowledged_generation=o.generation AND o.generation>e.prior_outcome_generation
        AND o.next_attempt_at IS NULL AND o.lease_token IS NULL AND o.lease_until IS NULL AND o.lease_generation IS NULL
        AND (e.source='VERIFIED_LOOKUP' OR (e.source='SIGNED_WEBHOOK' AND EXISTS (
            SELECT 1 FROM payment.provider_events source WHERE (source.provider,source.event_id,source.payment_id,source.body_digest,source.received_at)
                =(e.provider,e.provider_event_id,e.payment_id,e.source_sha256,e.observed_at))))
        AND NOT EXISTS (SELECT 1 FROM payment.payments other WHERE (other.tenant_id,other.country,other.customer_identity_id,other.order_reference)
            =(p.tenant_id,p.country,p.customer_identity_id,p.order_reference) AND other.id<>p.id)
        AND NOT EXISTS (SELECT 1 FROM payment.wallet_refund_receipts r WHERE r.payment_id=p.id)
        AND NOT EXISTS (SELECT 1 FROM payment.cod_allocations r WHERE r.payment_id=p.id)
        AND NOT EXISTS (SELECT 1 FROM payment.reconciliation_exceptions r WHERE r.payment_id=p.id)
    FOR UPDATE OF p,o NOWAIT;
EXCEPTION WHEN lock_not_available THEN RETURN;
END $$;
CREATE FUNCTION payment.verify_carrier_retained_checkout_payment(
    p_tenant uuid,p_country text,p_customer uuid,p_intent uuid,p_client_key text,p_payment uuid,
    p_method text,p_amount bigint,p_currency text,p_expires timestamptz,p_refunds jsonb
) RETURNS text LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE reference text; command_key text; proof text; zero_byte bytea:=decode('00','hex');
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
        OR ('00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[p_tenant,p_customer,p_intent,p_payment])) IS NOT TRUE
        OR (p_client_key ~ '^[A-Za-z0-9._:-]{16,128}$') IS NOT TRUE
        OR (isfinite(p_expires) AND p_amount BETWEEN 0 AND 9007199254740991) IS NOT TRUE
    THEN RETURN NULL; END IF;
    reference:='checkout-'||left(encode(sha256(convert_to(p_tenant::text,'UTF8')||zero_byte||
        convert_to(p_country,'UTF8')||zero_byte||convert_to(p_customer::text,'UTF8')||zero_byte||convert_to(p_client_key,'UTF8')),'hex'),16);
    command_key:='place-payment-'||left(encode(sha256(convert_to(p_intent::text,'UTF8')),'hex'),16);
    IF p_country IS DISTINCT FROM 'IN' OR p_currency IS DISTINCT FROM 'INR' OR jsonb_typeof(p_refunds) IS DISTINCT FROM 'array' THEN RETURN NULL; END IF;
    IF p_method='WALLET' AND p_amount=0 THEN
        IF jsonb_array_length(p_refunds)<>0 THEN RETURN NULL; END IF;
        RETURN payment.saved_address_checkout_wallet_marker_fingerprint(p_tenant,p_country,p_customer,
            p_intent,p_client_key,p_payment,p_currency,p_expires,clock_timestamp());
    END IF;
    IF NOT EXISTS (SELECT 1 FROM payment.payments p JOIN payment.initialization_authorizations i ON i.payment_id=p.id
        WHERE p.id=p_payment AND p.idempotency_key=command_key AND i.expires_at=p_expires) THEN RETURN NULL; END IF;
    SELECT captured.capture_sha256 INTO proof FROM payment.verify_carrier_retained_product_capture(
        p_tenant,p_country,p_customer,p_payment,reference,p_method,p_amount,p_currency,p_refunds) captured;
    RETURN proof;
END $$;
REVOKE ALL ON FUNCTION payment.verify_carrier_retained_product_capture(uuid,text,uuid,uuid,text,text,bigint,text,jsonb) FROM PUBLIC;
REVOKE ALL ON FUNCTION payment.verify_carrier_retained_checkout_payment(uuid,text,uuid,uuid,text,uuid,text,bigint,text,timestamptz,jsonb) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION payment.verify_carrier_retained_checkout_payment(uuid,text,uuid,uuid,text,uuid,text,bigint,text,timestamptz,jsonb) TO planext4u_commerce_owner;
RESET ROLE;
