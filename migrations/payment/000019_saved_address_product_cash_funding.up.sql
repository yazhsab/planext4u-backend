SET ROLE planext4u_payment_owner;

-- A zero WALLET marker records checkout state, while Wallet separately proves funds.
CREATE FUNCTION payment.saved_address_checkout_wallet_marker_fingerprint(
    p_tenant uuid,p_country text,p_subject uuid,p_intent uuid,p_client_key text,p_payment uuid,
    p_currency text,p_expires_at timestamptz,p_cutoff timestamptz
) RETURNS text
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    command_key text;
    marker_fingerprint text;
    checkout_reference text;
    zero_byte bytea:=decode('00','hex');
    result text;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
       OR ('00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[p_tenant,p_subject,p_intent,p_payment])) IS NOT TRUE
       OR (p_client_key ~ '^[A-Za-z0-9._:-]{16,128}$') IS NOT TRUE
       OR (isfinite(p_expires_at) AND isfinite(p_cutoff) AND p_cutoff<=clock_timestamp()) IS NOT TRUE
       OR NOT COALESCE((p_country='IN' AND p_currency='INR') OR (p_country='NG' AND p_currency='NGN'),false)
    THEN RETURN NULL; END IF;

    IF NOT pg_try_advisory_xact_lock(hashtextextended('franchise:'||p_tenant::text||':'||p_country,0))
    THEN RETURN NULL; END IF;

    checkout_reference:='checkout-'||left(encode(sha256(convert_to(p_tenant::text,'UTF8')||zero_byte||
        convert_to(p_country,'UTF8')||zero_byte||convert_to(p_subject::text,'UTF8')||zero_byte||
        convert_to(p_client_key,'UTF8')),'hex'),16);
    command_key:='place-payment-'||left(encode(sha256(convert_to(p_intent::text,'UTF8')),'hex'),16);
    -- Payment.Create fingerprints order reference, method, amount and
    -- currency as UTF-8 values separated by a single zero byte.
    marker_fingerprint:=encode(sha256(
        convert_to(checkout_reference,'UTF8')||decode('00','hex')||
        convert_to('WALLET','UTF8')||decode('00','hex')||
        convert_to('0','UTF8')||decode('00','hex')||convert_to(p_currency,'UTF8')
    ),'hex');
    SELECT encode(sha256(convert_to(jsonb_build_array('checkout-zero-wallet-marker-v1',p.id,p.tenant_id,p.country,
        p.customer_identity_id,p.order_reference,p.idempotency_key,p.request_fingerprint,p.currency,
        extract(epoch FROM p.created_at),c.response_payload)::text,'UTF8')),'hex')
    INTO result
    FROM payment.payments p
        JOIN payment.command_records c ON c.tenant_id=p.tenant_id AND c.country=p.country
            AND c.customer_identity_id=p.customer_identity_id AND c.idempotency_key=p.idempotency_key
            AND c.payment_id=p.id AND c.request_fingerprint=p.request_fingerprint
        WHERE p.id=p_payment AND p.tenant_id=p_tenant AND p.country=p_country::char(2)
            AND p.customer_identity_id=p_subject AND p.order_reference=checkout_reference
            AND p.idempotency_key=command_key AND p.request_fingerprint=marker_fingerprint
            AND p.method='WALLET' AND p.amount_minor=0 AND p.currency=p_currency
            AND p.status='CAPTURED' AND p.operation_state='READY'
            AND isfinite(p.created_at) AND p.created_at<p_expires_at AND p.created_at<=p_cutoff
            AND p.updated_at=p.created_at AND c.created_at=p.created_at
            AND p.provider_reference IS NULL AND p.provider_transaction_reference IS NULL
            AND p.refund_amount_minor IS NULL AND p.provider_refund_reference IS NULL
            AND p.client_handoff IS NULL
            AND p.cod_collected_minor=0 AND p.cod_cancelled_minor=0
            AND NOT EXISTS (SELECT 1 FROM payment.payments other
                WHERE other.tenant_id=p.tenant_id AND other.country=p.country
                  AND other.customer_identity_id=p.customer_identity_id
                  AND other.order_reference=p.order_reference AND other.id<>p.id)
            AND NOT EXISTS (SELECT 1 FROM payment.initialization_authorizations i WHERE i.payment_id=p.id)
            AND NOT EXISTS (SELECT 1 FROM payment.hosted_capture_evidence e WHERE e.payment_id=p.id)
            AND NOT EXISTS (SELECT 1 FROM payment.outcome_deliveries o WHERE o.payment_id=p.id)
            AND NOT EXISTS (SELECT 1 FROM payment.refund_allocations r WHERE r.payment_id=p.id)
            AND NOT EXISTS (SELECT 1 FROM payment.wallet_refund_receipts r WHERE r.payment_id=p.id)
            AND NOT EXISTS (SELECT 1 FROM payment.cod_allocations r WHERE r.payment_id=p.id)
            AND NOT EXISTS (SELECT 1 FROM payment.reconciliation_exceptions r WHERE r.payment_id=p.id);
    RETURN result;
END $$;
REVOKE ALL ON FUNCTION payment.saved_address_checkout_wallet_marker_fingerprint(uuid,text,uuid,uuid,text,uuid,text,timestamptz,timestamptz) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION payment.saved_address_checkout_wallet_marker_fingerprint(uuid,text,uuid,uuid,text,uuid,text,timestamptz,timestamptz)
    TO planext4u_commerce_owner;

-- Reuse the Payment owner's existing closed-funding contract and bind the
-- exact typed capture and acknowledgement to the retained Product receipt.
CREATE FUNCTION payment.saved_address_cash_topup_funding_fingerprint(
    p_tenant uuid,p_country text,p_subject uuid,p_topup uuid,p_payment uuid,
    p_method text,p_amount bigint,p_currency text,p_expires_at timestamptz,p_cutoff timestamptz
) RETURNS text LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE result text;
BEGIN
    IF (isfinite(p_cutoff) AND p_cutoff<=clock_timestamp()) IS NOT TRUE
       OR payment.saved_address_cash_topup_funding_closed(p_tenant,p_country,p_subject,p_topup,p_payment,
           p_method,p_amount,p_currency,p_expires_at) IS NOT TRUE THEN RETURN NULL; END IF;
    SELECT encode(sha256(convert_to(jsonb_build_array('cash-topup-funding-v1',p.id,p.tenant_id,p.country,
        p.customer_identity_id,p_topup,p.order_reference,p.idempotency_key,p.request_fingerprint,
        p.method,p.status,p.amount_minor,p.currency,extract(epoch FROM p.created_at),extract(epoch FROM p.updated_at),
        extract(epoch FROM p_expires_at),e.source,e.provider_event_id,e.source_sha256,e.provider_reference,
        e.provider_transaction_reference,extract(epoch FROM e.observed_at),o.generation,extract(epoch FROM o.updated_at))::text,'UTF8')),'hex')
    INTO result
    FROM payment.payments p
    JOIN payment.hosted_capture_evidence e ON e.payment_id=p.id
    JOIN payment.outcome_deliveries o ON o.payment_id=p.id
    WHERE p.id=p_payment AND isfinite(p.updated_at) AND p.updated_at BETWEEN p.created_at AND p_cutoff
        AND isfinite(o.updated_at) AND o.updated_at<=p_cutoff;
    RETURN result;
END $$;
REVOKE ALL ON FUNCTION payment.saved_address_cash_topup_funding_fingerprint(uuid,text,uuid,uuid,uuid,text,bigint,text,timestamptz,timestamptz) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION payment.saved_address_cash_topup_funding_fingerprint(uuid,text,uuid,uuid,uuid,text,bigint,text,timestamptz,timestamptz)
    TO planext4u_wallet_owner;
RESET ROLE;
