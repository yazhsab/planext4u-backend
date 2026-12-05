SET ROLE planext4u_payment_owner;

CREATE FUNCTION payment.verify_carrier_prepaid_product_capture(
    p_tenant uuid,p_country text,p_customer uuid,p_payment uuid,p_checkout_reference text,p_method text,p_amount bigint,p_currency text
) RETURNS TABLE(state text,capture_sha256 text) LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
       OR ('00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[p_tenant,p_customer,p_payment])) IS NOT TRUE
       OR (p_checkout_reference ~ '^checkout-[a-f0-9]{16}$') IS NOT TRUE
       OR (p_amount BETWEEN 1 AND 9007199254740991) IS NOT TRUE
       OR ((p_country='IN' AND p_method='RAZORPAY' AND p_currency='INR')
           OR (p_country='NG' AND p_method='PAYSTACK' AND p_currency='NGN')) IS NOT TRUE
       OR NOT pg_try_advisory_xact_lock(hashtextextended('franchise:'||p_tenant::text||':'||p_country,0))
    THEN RETURN; END IF;

    RETURN QUERY SELECT p.status,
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
        AND p.status IN ('CAPTURED','RECONCILED') AND p.operation_state='READY'
        AND p.refund_amount_minor IS NULL AND p.provider_refund_reference IS NULL AND p.cod_collected_minor=0 AND p.cod_cancelled_minor=0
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
        AND NOT EXISTS (SELECT 1 FROM payment.refund_allocations r WHERE r.payment_id=p.id)
        AND NOT EXISTS (SELECT 1 FROM payment.wallet_refund_receipts r WHERE r.payment_id=p.id)
        AND NOT EXISTS (SELECT 1 FROM payment.cod_allocations r WHERE r.payment_id=p.id)
        AND NOT EXISTS (SELECT 1 FROM payment.reconciliation_exceptions r WHERE r.payment_id=p.id)
    FOR UPDATE OF p,o NOWAIT;
EXCEPTION WHEN lock_not_available THEN RETURN;
END $$;
REVOKE ALL ON FUNCTION payment.verify_carrier_prepaid_product_capture(uuid,text,uuid,uuid,text,text,bigint,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION payment.verify_carrier_prepaid_product_capture(uuid,text,uuid,uuid,text,text,bigint,text)
    TO planext4u_fulfillment_runtime;
COMMENT ON FUNCTION payment.verify_carrier_prepaid_product_capture(uuid,text,uuid,uuid,text,text,bigint,text)
    IS 'Returns exact independently authenticated Checkout capture evidence only while the current Payment outcome is acknowledged and has no refund or reconciliation exception.';
RESET ROLE;
