SET ROLE planext4u_payment_owner;

-- Booking uses a captured zero-value WALLET marker for a fully wallet-paid
-- purchase. Wallet separately proves the actual cash or points debit.
CREATE FUNCTION payment.saved_address_booking_wallet_marker_closed(
    p_tenant uuid,p_country text,p_subject uuid,p_booking uuid,p_payment uuid,
    p_currency text,p_expires_at timestamptz
) RETURNS boolean
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    command_key text;
    marker_fingerprint text;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
       OR p_tenant IS NULL OR p_subject IS NULL OR p_booking IS NULL OR p_payment IS NULL
       OR p_expires_at IS NULL OR NOT isfinite(p_expires_at)
       OR NOT COALESCE((p_country='IN' AND p_currency='INR') OR (p_country='NG' AND p_currency='NGN'),false)
    THEN RETURN false; END IF;

    IF NOT pg_try_advisory_xact_lock(hashtextextended('franchise:'||p_tenant::text||':'||p_country,0))
    THEN RETURN false; END IF;

    command_key:='booking-create-'||p_booking::text||'-payment';
    -- Payment.Create fingerprints order reference, method, amount and
    -- currency as UTF-8 values separated by a single zero byte.
    marker_fingerprint:=encode(sha256(
        convert_to(p_booking::text,'UTF8')||decode('00','hex')||
        convert_to('WALLET','UTF8')||decode('00','hex')||
        convert_to('0','UTF8')||decode('00','hex')||convert_to(p_currency,'UTF8')
    ),'hex');
    RETURN EXISTS (
        SELECT 1 FROM payment.payments p
        JOIN payment.command_records c ON c.tenant_id=p.tenant_id AND c.country=p.country
            AND c.customer_identity_id=p.customer_identity_id AND c.idempotency_key=p.idempotency_key
            AND c.payment_id=p.id AND c.request_fingerprint=p.request_fingerprint
        WHERE p.id=p_payment AND p.tenant_id=p_tenant AND p.country=p_country::char(2)
            AND p.customer_identity_id=p_subject AND p.order_reference=p_booking::text
            AND p.idempotency_key=command_key AND p.request_fingerprint=marker_fingerprint
            AND p.method='WALLET' AND p.amount_minor=0 AND p.currency=p_currency
            AND p.status='CAPTURED' AND p.operation_state='READY'
            AND isfinite(p.created_at) AND p.created_at<p_expires_at
            AND p.updated_at=p.created_at AND c.created_at=p.created_at
            AND p.provider_reference IS NULL AND p.provider_transaction_reference IS NULL
            AND p.refund_amount_minor IS NULL AND p.provider_refund_reference IS NULL
            AND p.payer IS NULL AND p.client_handoff IS NULL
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
            AND NOT EXISTS (SELECT 1 FROM payment.reconciliation_exceptions r WHERE r.payment_id=p.id)
    );
END $$;
REVOKE ALL ON FUNCTION payment.saved_address_booking_wallet_marker_closed(uuid,text,uuid,uuid,uuid,text,timestamptz) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION payment.saved_address_booking_wallet_marker_closed(uuid,text,uuid,uuid,uuid,text,timestamptz)
    TO planext4u_booking_owner;

-- Wallet binds the credited top-up ledger and its authorization to this
-- provider receipt. Payment independently verifies the exact hosted command,
-- typed capture, current acknowledgement and absence of refund ambiguity.
CREATE FUNCTION payment.saved_address_cash_topup_funding_closed(
    p_tenant uuid,p_country text,p_subject uuid,p_topup uuid,p_payment uuid,
    p_method text,p_amount bigint,p_currency text,p_expires_at timestamptz
) RETURNS boolean
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    command_key text;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
       OR p_tenant IS NULL OR p_subject IS NULL OR p_topup IS NULL OR p_payment IS NULL
       OR p_expires_at IS NULL OR NOT isfinite(p_expires_at)
       OR p_amount IS NULL OR p_amount NOT BETWEEN 1 AND 9007199254740991
       OR NOT COALESCE((p_country='IN' AND p_method='RAZORPAY' AND p_currency='INR')
            OR (p_country='NG' AND p_method='PAYSTACK' AND p_currency='NGN'),false)
    THEN RETURN false; END IF;

    IF NOT pg_try_advisory_xact_lock(hashtextextended('franchise:'||p_tenant::text||':'||p_country,0))
    THEN RETURN false; END IF;

    command_key:='cash-topup-'||p_topup::text;
    RETURN EXISTS (
        SELECT 1 FROM payment.payments p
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
            AND p.customer_identity_id=p_subject AND p.order_reference=command_key
            AND p.idempotency_key=command_key AND p.request_fingerprint ~ '^[a-f0-9]{64}$'
            AND p.method=p_method AND p.amount_minor=p_amount AND p.currency=p_currency
            AND i.expires_at=p_expires_at AND isfinite(p.created_at) AND i.expires_at>p.created_at
            AND e.observed_at BETWEEN p.created_at AND o.updated_at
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
            AND NOT EXISTS (SELECT 1 FROM payment.reconciliation_exceptions r WHERE r.payment_id=p.id)
    );
END $$;
REVOKE ALL ON FUNCTION payment.saved_address_cash_topup_funding_closed(uuid,text,uuid,uuid,uuid,text,bigint,text,timestamptz) FROM PUBLIC;
GRANT USAGE ON SCHEMA payment TO planext4u_wallet_owner;
GRANT EXECUTE ON FUNCTION payment.saved_address_cash_topup_funding_closed(uuid,text,uuid,uuid,uuid,text,bigint,text,timestamptz)
    TO planext4u_wallet_owner;

RESET ROLE;
