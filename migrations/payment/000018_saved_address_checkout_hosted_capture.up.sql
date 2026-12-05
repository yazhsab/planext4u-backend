SET ROLE planext4u_payment_owner;

-- These owner rows contribute to the read proof even when an outcome is
-- acknowledged without a concurrent write to the payment itself.
CREATE TRIGGER a_retained_checkout_scope BEFORE INSERT OR UPDATE OR DELETE ON payment.outcome_deliveries
    FOR EACH ROW EXECUTE FUNCTION payment.lock_retained_source_scope();
CREATE TRIGGER a_retained_checkout_scope BEFORE INSERT OR UPDATE OR DELETE ON payment.command_records
    FOR EACH ROW EXECUTE FUNCTION payment.lock_retained_source_scope();
CREATE TRIGGER a_retained_checkout_scope BEFORE INSERT OR UPDATE OR DELETE ON payment.cod_allocations
    FOR EACH ROW EXECUTE FUNCTION payment.lock_retained_source_scope();
CREATE TRIGGER a_retained_checkout_scope BEFORE INSERT OR UPDATE OR DELETE ON payment.wallet_refund_receipts
    FOR EACH ROW EXECUTE FUNCTION payment.lock_retained_source_scope();

CREATE FUNCTION payment.saved_address_checkout_hosted_capture_fingerprint(
    p_tenant uuid,p_country text,p_subject uuid,p_intent uuid,p_client_key text,p_payment uuid,
    p_method text,p_amount bigint,p_currency text,p_expires_at timestamptz,p_cutoff timestamptz
) RETURNS text LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    source_reference text;
    command_key text;
    zero_byte bytea:=decode('00','hex');
    result text;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
       OR ('00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[p_tenant,p_subject,p_intent,p_payment])) IS NOT TRUE
       OR (p_client_key ~ '^[A-Za-z0-9._:-]{16,128}$') IS NOT TRUE
       OR (isfinite(p_expires_at) AND isfinite(p_cutoff) AND p_cutoff<=clock_timestamp()) IS NOT TRUE
       OR (p_amount BETWEEN 1 AND 9007199254740991) IS NOT TRUE
       OR ((p_country='IN' AND p_method='RAZORPAY' AND p_currency='INR')
           OR (p_country='NG' AND p_method='PAYSTACK' AND p_currency='NGN')) IS NOT TRUE
    THEN RETURN NULL; END IF;

    IF NOT pg_try_advisory_xact_lock(hashtextextended('franchise:'||p_tenant::text||':'||p_country,0))
    THEN RETURN NULL; END IF;

    -- Checkout's normal intent derives both references from its own identity
    -- and request. The caller supplies no payment command or provider locator.
    source_reference:='checkout-'||left(encode(sha256(convert_to(p_tenant::text,'UTF8')||zero_byte||
        convert_to(p_country,'UTF8')||zero_byte||convert_to(p_subject::text,'UTF8')||zero_byte||
        convert_to(p_client_key,'UTF8')),'hex'),16);
    command_key:='place-payment-'||left(encode(sha256(convert_to(p_intent::text,'UTF8')),'hex'),16);

    SELECT encode(sha256(convert_to(jsonb_build_array('checkout-hosted-capture-v1',p.id,
        p.tenant_id,p.country,p.customer_identity_id,p_intent,p.order_reference,p.idempotency_key,
        p.request_fingerprint,p.method,p.amount_minor,p.currency,p.status,extract(epoch FROM p.updated_at),
        extract(epoch FROM c.created_at),extract(epoch FROM i.expires_at),
        e.source,e.provider_event_id,e.source_sha256,e.provider_reference,e.provider_transaction_reference,
        extract(epoch FROM e.observed_at),o.generation,extract(epoch FROM o.updated_at))::text,'UTF8')),'hex')
    INTO result
    FROM payment.payments p
    JOIN payment.command_records c ON c.tenant_id=p.tenant_id AND c.country=p.country
        AND c.customer_identity_id=p.customer_identity_id AND c.idempotency_key=p.idempotency_key
        AND c.payment_id=p.id AND c.request_fingerprint=p.request_fingerprint
    JOIN payment.initialization_authorizations i ON i.payment_id=p.id
    JOIN payment.hosted_capture_evidence e ON e.payment_id=p.id AND e.tenant_id=p.tenant_id
        AND e.country=p.country AND e.customer_identity_id=p.customer_identity_id
        AND e.provider=p.method AND e.provider_reference=p.provider_reference
        AND e.provider_transaction_reference=p.provider_transaction_reference
        AND e.amount_minor=p.amount_minor AND e.currency=p.currency
    JOIN payment.outcome_deliveries o ON o.payment_id=p.id AND o.tenant_id=p.tenant_id
        AND o.country=p.country AND o.customer_identity_id=p.customer_identity_id
    WHERE p.id=p_payment AND p.tenant_id=p_tenant AND p.country=p_country::char(2)
        AND p.customer_identity_id=p_subject AND p.order_reference=source_reference
        AND p.idempotency_key=command_key AND p.request_fingerprint ~ '^[a-f0-9]{64}$'
        AND p.method=p_method AND p.amount_minor=p_amount AND p.currency=p_currency
        AND i.expires_at=p_expires_at AND isfinite(p.created_at) AND i.expires_at>p.created_at
        AND e.observed_at BETWEEN p.created_at AND o.updated_at
        AND isfinite(p.updated_at) AND p.updated_at BETWEEN p.created_at AND p_cutoff
        AND isfinite(o.updated_at) AND o.updated_at<=p_cutoff
        AND p.status IN ('CAPTURED','RECONCILED') AND p.operation_state='READY'
        AND p.refund_amount_minor IS NULL AND p.provider_refund_reference IS NULL
        AND p.cod_collected_minor=0 AND p.cod_cancelled_minor=0
        AND o.acknowledged_generation=o.generation AND o.generation>e.prior_outcome_generation
        AND o.next_attempt_at IS NULL AND o.lease_token IS NULL AND o.lease_until IS NULL AND o.lease_generation IS NULL
        AND NOT EXISTS (SELECT 1 FROM payment.payments other
            WHERE other.tenant_id=p.tenant_id AND other.country=p.country
              AND other.customer_identity_id=p.customer_identity_id
              AND other.order_reference=p.order_reference AND other.id<>p.id)
        AND NOT EXISTS (SELECT 1 FROM payment.refund_allocations r WHERE r.payment_id=p.id)
        AND NOT EXISTS (SELECT 1 FROM payment.wallet_refund_receipts r WHERE r.payment_id=p.id)
        AND NOT EXISTS (SELECT 1 FROM payment.cod_allocations r WHERE r.payment_id=p.id)
        AND NOT EXISTS (SELECT 1 FROM payment.reconciliation_exceptions r WHERE r.payment_id=p.id);
    RETURN result;
END $$;
REVOKE ALL ON FUNCTION payment.saved_address_checkout_hosted_capture_fingerprint(uuid,text,uuid,uuid,text,uuid,text,bigint,text,timestamptz,timestamptz) FROM PUBLIC;
GRANT USAGE ON SCHEMA payment TO planext4u_commerce_owner;
GRANT EXECUTE ON FUNCTION payment.saved_address_checkout_hosted_capture_fingerprint(uuid,text,uuid,uuid,text,uuid,text,bigint,text,timestamptz,timestamptz)
    TO planext4u_commerce_owner;
COMMENT ON FUNCTION payment.saved_address_checkout_hosted_capture_fingerprint(uuid,text,uuid,uuid,text,uuid,text,bigint,text,timestamptz,timestamptz)
    IS 'Read-only digest of an exact fully hosted checkout payment and acknowledged authenticated outcome before the supplied cutoff. NULL means unknown, unsupported or retained.';

RESET ROLE;
