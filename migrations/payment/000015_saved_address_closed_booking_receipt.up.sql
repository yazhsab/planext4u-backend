SET ROLE planext4u_payment_owner;

CREATE INDEX payment_saved_address_booking_source
    ON payment.payments(tenant_id,country,customer_identity_id,order_reference);
CREATE INDEX payment_saved_address_booking_capture
    ON payment.provider_events(payment_id,provider)
    WHERE response_payload->>'status'='CAPTURED';
CREATE INDEX payment_saved_address_booking_exception
    ON payment.reconciliation_exceptions(payment_id);

-- A single closed hosted deposit can support erasure of a saved address copy.
-- Booking establishes service completion and provider-only tender separately.
-- The result never discloses payment, provider, customer or address details.
CREATE FUNCTION payment.saved_address_booking_deposit_closed(
    p_tenant uuid,p_country text,p_subject uuid,p_booking uuid,p_payment uuid,
    p_method text,p_amount bigint,p_currency text
) RETURNS boolean
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
        OR p_tenant IS NULL OR p_subject IS NULL OR p_booking IS NULL OR p_payment IS NULL
        OR p_amount IS NULL OR p_amount NOT BETWEEN 1 AND 9007199254740991
        OR NOT COALESCE(
            (p_country='IN' AND p_method='RAZORPAY' AND p_currency='INR')
            OR (p_country='NG' AND p_method='PAYSTACK' AND p_currency='NGN'),false)
    THEN RETURN false; END IF;

    -- Payment, refund allocation and reconciliation exception mutations
    -- already acquire the shared form of this owner lifecycle fence. Signed
    -- provider evidence and a newer delivery generation commit with those
    -- mutations. An acknowledged generation cannot become due again on its own.
    -- Try the exclusive lock before taking a fresh READ COMMITTED snapshot.
    IF NOT pg_try_advisory_xact_lock(hashtextextended('franchise:'||p_tenant::text||':'||p_country,0))
    THEN RETURN false; END IF;

    RETURN EXISTS (
        SELECT 1
        FROM payment.payments p
        JOIN payment.command_records c ON c.tenant_id=p.tenant_id AND c.country=p.country
            AND c.customer_identity_id=p.customer_identity_id AND c.idempotency_key=p.idempotency_key
            AND c.payment_id=p.id AND c.request_fingerprint=p.request_fingerprint
        JOIN payment.initialization_authorizations i ON i.payment_id=p.id
        JOIN payment.outcome_deliveries o ON o.payment_id=p.id AND o.tenant_id=p.tenant_id AND o.country=p.country
            AND o.customer_identity_id=p.customer_identity_id
        WHERE p.id=p_payment AND p.tenant_id=p_tenant AND p.country=p_country::char(2)
            AND p.customer_identity_id=p_subject AND p.order_reference=p_booking::text
            AND p.idempotency_key='booking-create-'||p_booking::text||'-payment'
            AND p.method=p_method AND p.amount_minor=p_amount AND p.currency=p_currency
            AND p.request_fingerprint ~ '^[a-f0-9]{64}$'
            AND isfinite(i.expires_at) AND i.expires_at>p.created_at
            AND p.status IN ('CAPTURED','RECONCILED') AND p.operation_state='READY'
            AND p.provider_reference ~ '^[A-Za-z0-9._:-]{1,128}$'
            AND p.provider_transaction_reference ~ '^[A-Za-z0-9._:-]{1,128}$'
            AND p.refund_amount_minor IS NULL AND p.provider_refund_reference IS NULL
            AND p.cod_collected_minor=0 AND p.cod_cancelled_minor=0
            AND o.acknowledged_generation=o.generation AND o.next_attempt_at IS NULL
            AND o.lease_token IS NULL AND o.lease_until IS NULL AND o.lease_generation IS NULL
            AND NOT EXISTS (SELECT 1 FROM payment.payments other
                WHERE other.tenant_id=p.tenant_id AND other.country=p.country
                  AND other.customer_identity_id=p.customer_identity_id
                  AND other.order_reference=p.order_reference AND other.id<>p.id)
            AND NOT EXISTS (SELECT 1 FROM payment.refund_allocations r WHERE r.payment_id=p.id)
            AND NOT EXISTS (SELECT 1 FROM payment.wallet_refund_receipts r WHERE r.payment_id=p.id)
            AND NOT EXISTS (SELECT 1 FROM payment.cod_allocations r WHERE r.payment_id=p.id)
            AND NOT EXISTS (SELECT 1 FROM payment.reconciliation_exceptions r WHERE r.payment_id=p.id)
            AND EXISTS (
                SELECT 1 FROM payment.provider_events e
                WHERE e.payment_id=p.id AND e.provider=p.method AND e.body_digest ~ '^[a-f0-9]{64}$'
                  AND e.received_at BETWEEN p.created_at AND o.updated_at
                  AND e.response_payload->>'status'='CAPTURED'
                  AND e.response_payload->>'id'=p.id::text
                  AND e.response_payload->>'order_reference'=p.order_reference
                  AND e.response_payload->>'method'=p.method
                  AND e.response_payload->'amount'=jsonb_build_object('amount_minor',p.amount_minor,'currency',p.currency::text)
                  AND e.response_payload->>'provider_reference'=p.provider_reference
                  AND e.response_payload->>'provider_transaction_reference'=p.provider_transaction_reference
            )
    );
END $$;
REVOKE ALL ON FUNCTION payment.saved_address_booking_deposit_closed(uuid,text,uuid,uuid,uuid,text,bigint,text) FROM PUBLIC;
GRANT USAGE ON SCHEMA payment TO planext4u_booking_owner;
GRANT EXECUTE ON FUNCTION payment.saved_address_booking_deposit_closed(uuid,text,uuid,uuid,uuid,text,bigint,text) TO planext4u_booking_owner;
RESET ROLE;
