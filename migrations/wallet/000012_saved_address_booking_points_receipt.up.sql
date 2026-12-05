SET ROLE planext4u_wallet_owner;

CREATE INDEX saved_address_booking_point_debit
    ON wallet.ledger_entries(tenant_id,country,customer_identity_id,source_reference)
    WHERE entry_type='DEBIT';
CREATE INDEX saved_address_booking_point_reversal
    ON wallet.ledger_entries(reverses_entry_id) WHERE reverses_entry_id IS NOT NULL;

-- Prove one original booking debit under the same wallet account and country
-- fences as redemptions and reversals. Booking supplies the reviewed terms.
CREATE FUNCTION wallet.saved_address_booking_points_debit_closed(
    p_tenant uuid,p_country text,p_subject uuid,p_booking uuid,p_debit uuid,p_points bigint,p_expires_at timestamptz
) RETURNS boolean LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
        OR p_tenant IS NULL OR p_subject IS NULL OR p_booking IS NULL OR p_debit IS NULL
        OR p_country IS NULL OR p_country NOT IN ('IN','NG')
        OR p_points IS NULL OR p_points NOT BETWEEN 1 AND 9007199254740991
        OR p_expires_at IS NULL OR NOT isfinite(p_expires_at)
    THEN RETURN false; END IF;

    -- Never wait for a wallet operation that already holds this account
    -- and is about to request the country fence.
    PERFORM 1 FROM wallet.accounts WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=p_subject
        FOR UPDATE NOWAIT;
    IF NOT FOUND OR NOT pg_try_advisory_xact_lock(hashtextextended('franchise:'||p_tenant::text||':'||p_country,0))
    THEN RETURN false; END IF;

    RETURN EXISTS (
        SELECT 1 FROM wallet.ledger_entries d
        JOIN wallet.point_purchase_authorizations a ON a.debit_entry_id=d.id
            AND a.tenant_id=d.tenant_id AND a.country=d.country AND a.customer_identity_id=d.customer_identity_id
        WHERE d.id=p_debit AND d.tenant_id=p_tenant AND d.country=p_country AND d.customer_identity_id=p_subject
          AND d.entry_type='DEBIT' AND d.category='CHECKOUT_REDEMPTION' AND d.delta_points=-p_points
          AND d.source_reference=p_booking::text AND d.idempotency_key='booking-create-'||p_booking::text||'-wallet'
          AND d.reverses_entry_id IS NULL AND d.original_expiry_at IS NULL
          AND d.request_fingerprint ~ '^[a-f0-9]{64}$'
          AND isfinite(d.created_at) AND d.created_at<p_expires_at
          AND a.points=p_points AND a.source_reference=d.source_reference
          AND a.idempotency_key=d.idempotency_key AND a.request_fingerprint=d.request_fingerprint AND a.expires_at=p_expires_at
          AND NOT EXISTS (SELECT 1 FROM wallet.ledger_entries r WHERE r.reverses_entry_id=d.id)
          AND NOT EXISTS (SELECT 1 FROM wallet.ledger_entries other
              WHERE other.tenant_id=d.tenant_id AND other.country=d.country AND other.customer_identity_id=d.customer_identity_id
                AND other.source_reference=d.source_reference AND other.entry_type='DEBIT' AND other.id<>d.id)
          AND (SELECT sum(x.allocated_points)=p_points AND bool_and(x.refunded_points=0
                  AND credit.tenant_id=d.tenant_id AND credit.country=d.country AND credit.customer_identity_id=d.customer_identity_id
                  AND credit.entry_type='CREDIT')
              FROM wallet.debit_allocations x JOIN wallet.ledger_entries credit ON credit.id=x.credit_entry_id
              WHERE x.debit_entry_id=d.id)
    );
EXCEPTION WHEN lock_not_available THEN RETURN false;
END $$;
REVOKE ALL ON FUNCTION wallet.saved_address_booking_points_debit_closed(uuid,text,uuid,uuid,uuid,bigint,timestamptz) FROM PUBLIC;
GRANT USAGE ON SCHEMA wallet TO planext4u_booking_owner;
GRANT EXECUTE ON FUNCTION wallet.saved_address_booking_points_debit_closed(uuid,text,uuid,uuid,uuid,bigint,timestamptz) TO planext4u_booking_owner;
RESET ROLE;
