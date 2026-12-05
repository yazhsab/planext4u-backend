SET ROLE planext4u_payment_owner;

CREATE TABLE payment.hosted_capture_evidence (
    payment_id uuid PRIMARY KEY REFERENCES payment.payments(id),
    tenant_id uuid NOT NULL,
    country char(2) NOT NULL,
    customer_identity_id uuid NOT NULL,
    provider text NOT NULL,
    provider_reference text NOT NULL CHECK (provider_reference ~ '^[A-Za-z0-9._:-]{1,128}$'),
    provider_transaction_reference text NOT NULL CHECK (provider_transaction_reference ~ '^[A-Za-z0-9._:-]{1,128}$'),
    amount_minor bigint NOT NULL CHECK (amount_minor BETWEEN 1 AND 9007199254740991),
    currency char(3) NOT NULL,
    source text NOT NULL CHECK (source IN ('SIGNED_WEBHOOK','VERIFIED_LOOKUP')),
    provider_event_id text,
    source_sha256 text NOT NULL CHECK (source_sha256 ~ '^[a-f0-9]{64}$'),
    observed_at timestamptz NOT NULL CHECK (isfinite(observed_at)),
    prior_outcome_generation bigint NOT NULL CHECK (prior_outcome_generation>=0),
    CHECK ((country='IN' AND provider='RAZORPAY' AND currency='INR')
        OR (country='NG' AND provider='PAYSTACK' AND currency='NGN'
            AND provider_transaction_reference ~ '^paystack-[1-9][0-9]*$')),
    CHECK ((source='SIGNED_WEBHOOK')=(provider_event_id IS NOT NULL)),
    FOREIGN KEY (provider,provider_event_id) REFERENCES payment.provider_events(provider,event_id)
);
COMMENT ON TABLE payment.hosted_capture_evidence IS 'First exact typed capture from a newly authenticated native webhook or provider lookup. No provider response bodies, secrets, or legacy event backfill.';

CREATE FUNCTION payment.reject_hosted_capture_evidence_mutation()
RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
    RAISE EXCEPTION 'hosted capture evidence is immutable';
END $$;
REVOKE ALL ON FUNCTION payment.reject_hosted_capture_evidence_mutation() FROM PUBLIC;
CREATE TRIGGER hosted_capture_evidence_immutable
    BEFORE UPDATE OR DELETE OR TRUNCATE ON payment.hosted_capture_evidence
    FOR EACH STATEMENT EXECUTE FUNCTION payment.reject_hosted_capture_evidence_mutation();

-- The authenticated Payment adapter is the writer. Payment rows and the
-- native event reference are checked independently, without reading JSON.
-- The writer enqueues a new outcome in the same transaction after insertion.
CREATE FUNCTION payment.record_hosted_capture_evidence(
    p_tenant uuid,p_country text,p_subject uuid,p_payment uuid,p_provider text,
    p_reference text,p_transaction text,p_amount bigint,p_currency text,
    p_source text,p_event text,p_digest text,p_observed_at timestamptz
) RETURNS boolean
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
       OR p_tenant IS NULL OR p_subject IS NULL OR p_payment IS NULL
       OR p_amount IS NULL OR p_amount NOT BETWEEN 1 AND 9007199254740991
       OR NOT COALESCE((p_country='IN' AND p_provider='RAZORPAY' AND p_currency='INR')
            OR (p_country='NG' AND p_provider='PAYSTACK' AND p_currency='NGN'
                AND p_transaction ~ '^paystack-[1-9][0-9]*$'),false)
       OR NOT COALESCE(p_reference ~ '^[A-Za-z0-9._:-]{1,128}$'
            AND p_transaction ~ '^[A-Za-z0-9._:-]{1,128}$'
            AND p_digest ~ '^[a-f0-9]{64}$' AND isfinite(p_observed_at),false)
       OR NOT COALESCE((p_source='SIGNED_WEBHOOK' AND p_event ~ '^[A-Za-z0-9._:-]{1,128}$')
            OR (p_source='VERIFIED_LOOKUP' AND p_event IS NULL),false)
    THEN RAISE EXCEPTION 'invalid hosted capture evidence'; END IF;

    PERFORM pg_advisory_xact_lock_shared(hashtextextended('franchise:'||p_tenant::text||':'||p_country,0));
    IF NOT EXISTS (
        SELECT 1 FROM payment.payments p WHERE p.id=p_payment AND p.tenant_id=p_tenant
          AND p.country=p_country::char(2) AND p.customer_identity_id=p_subject
          AND p.method=p_provider AND p.amount_minor=p_amount AND p.currency=p_currency
          AND p.provider_reference=p_reference AND p.provider_transaction_reference=p_transaction
          AND p.status IN ('CAPTURED','RECONCILED') AND p.operation_state='READY'
          AND p.refund_amount_minor IS NULL AND p.provider_refund_reference IS NULL
          AND p.created_at<=p_observed_at
    ) OR (p_source='SIGNED_WEBHOOK' AND NOT EXISTS (
        SELECT 1 FROM payment.provider_events e WHERE e.provider=p_provider AND e.event_id=p_event
          AND e.payment_id=p_payment AND e.body_digest=p_digest AND e.received_at=p_observed_at
    )) THEN RAISE EXCEPTION 'hosted capture evidence does not match payment'; END IF;

    INSERT INTO payment.hosted_capture_evidence (
        payment_id,tenant_id,country,customer_identity_id,provider,provider_reference,
        provider_transaction_reference,amount_minor,currency,source,provider_event_id,
        source_sha256,observed_at,prior_outcome_generation
    ) VALUES (
        p_payment,p_tenant,p_country,p_subject,p_provider,p_reference,p_transaction,p_amount,
        p_currency,p_source,p_event,p_digest,p_observed_at,
        COALESCE((SELECT o.generation FROM payment.outcome_deliveries o WHERE o.payment_id=p_payment),0)
    ) ON CONFLICT (payment_id) DO NOTHING;
    RETURN FOUND;
END $$;
REVOKE ALL ON FUNCTION payment.record_hosted_capture_evidence(uuid,text,uuid,uuid,text,text,text,bigint,text,text,text,text,timestamptz) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION payment.record_hosted_capture_evidence(uuid,text,uuid,uuid,text,text,text,bigint,text,text,text,text,timestamptz)
    TO planext4u_payment_runtime;

CREATE FUNCTION payment.saved_address_booking_hosted_capture_closed(
    p_tenant uuid,p_country text,p_subject uuid,p_payment uuid,p_source uuid,
    p_kind text,p_method text,p_amount bigint,p_currency text,p_expires_at timestamptz
) RETURNS boolean
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    command_key text;
    source_reference text;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
       OR p_tenant IS NULL OR p_subject IS NULL OR p_source IS NULL OR p_payment IS NULL
       OR p_expires_at IS NULL OR NOT isfinite(p_expires_at)
       OR p_amount IS NULL OR p_amount NOT BETWEEN 1 AND 9007199254740991
       OR NOT COALESCE((p_country='IN' AND p_method='RAZORPAY' AND p_currency='INR')
            OR (p_country='NG' AND p_method='PAYSTACK' AND p_currency='NGN'),false)
    THEN RETURN false; END IF;

    CASE p_kind
        WHEN 'DEPOSIT' THEN
            source_reference:=p_source::text;
            command_key:='booking-create-'||source_reference||'-payment';
        WHEN 'BALANCE' THEN
            source_reference:='booking-balance-'||p_source::text;
            command_key:=source_reference;
        ELSE RETURN false;
    END CASE;

    IF NOT pg_try_advisory_xact_lock(hashtextextended('franchise:'||p_tenant::text||':'||p_country,0))
    THEN RETURN false; END IF;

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
            AND p.customer_identity_id=p_subject AND p.order_reference=source_reference
            AND p.idempotency_key=command_key AND p.request_fingerprint ~ '^[a-f0-9]{64}$'
            AND p.method=p_method AND p.amount_minor=p_amount AND p.currency=p_currency
            AND i.expires_at=p_expires_at AND i.expires_at>p.created_at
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
REVOKE ALL ON FUNCTION payment.saved_address_booking_hosted_capture_closed(uuid,text,uuid,uuid,uuid,text,text,bigint,text,timestamptz) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION payment.saved_address_booking_hosted_capture_closed(uuid,text,uuid,uuid,uuid,text,text,bigint,text,timestamptz)
    TO planext4u_booking_owner;

RESET ROLE;
