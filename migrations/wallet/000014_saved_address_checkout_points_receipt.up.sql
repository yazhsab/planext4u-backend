SET ROLE planext4u_wallet_owner;

CREATE FUNCTION wallet.saved_address_checkout_points_debit_fingerprint(
    p_tenant uuid,p_country text,p_subject uuid,p_intent uuid,p_client_key text,p_debit uuid,
    p_points bigint,p_expires_at timestamptz,p_cutoff timestamptz
) RETURNS text LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    checkout_reference text;
    command_key text;
    expiry_utc timestamp;
    expiry_rfc3339 text;
    request_sha256 text;
    zero_byte bytea:=decode('00','hex');
    fingerprint text;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
       OR ('00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[p_tenant,p_subject,p_intent,p_debit])) IS NOT TRUE
       OR (p_country IN ('IN','NG')) IS NOT TRUE
       OR (p_client_key ~ '^[A-Za-z0-9._:-]{16,128}$') IS NOT TRUE
       OR (p_points BETWEEN 1 AND 9007199254740991) IS NOT TRUE
       OR (isfinite(p_expires_at) AND isfinite(p_cutoff) AND p_cutoff<=clock_timestamp()) IS NOT TRUE
    THEN RETURN NULL; END IF;

    PERFORM 1 FROM wallet.accounts WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=p_subject
        FOR UPDATE NOWAIT;
    IF NOT FOUND OR NOT pg_try_advisory_xact_lock(hashtextextended('franchise:'||p_tenant::text||':'||p_country,0))
    THEN RETURN NULL; END IF;

    checkout_reference:='checkout-'||left(encode(sha256(convert_to(p_tenant::text,'UTF8')||zero_byte||
        convert_to(p_country,'UTF8')||zero_byte||convert_to(p_subject::text,'UTF8')||zero_byte||
        convert_to(p_client_key,'UTF8')),'hex'),16);
    command_key:='place-wallet-'||left(encode(sha256(convert_to(p_intent::text,'UTF8')),'hex'),16);
    -- RedeemBefore truncates to PostgreSQL microseconds before formatting
    -- RFC3339Nano in UTC. Go omits trailing fractional zeroes.
    expiry_utc:=p_expires_at AT TIME ZONE 'UTC';
    IF extract(year FROM expiry_utc) NOT BETWEEN 1 AND 9999 THEN RETURN NULL; END IF;
    expiry_rfc3339:=to_char(expiry_utc,'YYYY-MM-DD"T"HH24:MI:SS')||
        COALESCE('.'||NULLIF(rtrim(to_char(expiry_utc,'US'),'0'),''),'')||'Z';
    request_sha256:=encode(sha256(convert_to('redeem-before','UTF8')||zero_byte||
        convert_to(checkout_reference,'UTF8')||zero_byte||convert_to(p_points::text,'UTF8')||zero_byte||
        convert_to(expiry_rfc3339,'UTF8')),'hex');

    -- Existing writers lock the account. Lock the scoped debit and its
    -- allocations too so a repair cannot change the proof before commit.
    PERFORM 1 FROM wallet.ledger_entries d WHERE d.id=p_debit AND d.tenant_id=p_tenant
        AND d.country=p_country AND d.customer_identity_id=p_subject FOR UPDATE NOWAIT;
    IF NOT FOUND THEN RETURN NULL; END IF;
    PERFORM 1 FROM wallet.debit_allocations WHERE debit_entry_id=p_debit LIMIT 501 FOR UPDATE NOWAIT;
    PERFORM lot.ledger_entry_id FROM wallet.debit_allocations x
        JOIN wallet.credit_lots lot ON lot.ledger_entry_id=x.credit_entry_id
        WHERE x.debit_entry_id=p_debit ORDER BY lot.ledger_entry_id LIMIT 501 FOR UPDATE OF lot NOWAIT;

    SELECT encode(sha256(convert_to(jsonb_build_array('checkout-points-debit-v1',d.id,
        d.tenant_id,d.country,d.customer_identity_id,p_intent,d.source_reference,d.idempotency_key,
        d.request_fingerprint,d.delta_points,extract(epoch FROM d.created_at),extract(epoch FROM a.expires_at),
        allocated.entries)::text,'UTF8')),'hex')
    INTO fingerprint
    FROM wallet.ledger_entries d
    JOIN wallet.point_purchase_authorizations a ON a.debit_entry_id=d.id AND a.tenant_id=d.tenant_id
        AND a.country=d.country AND a.customer_identity_id=d.customer_identity_id
    CROSS JOIN LATERAL (
        SELECT count(*) AS count,sum(x.allocated_points) AS points,
            bool_and((x.refunded_points=0 AND credit.tenant_id=d.tenant_id AND credit.country=d.country
                AND credit.customer_identity_id=d.customer_identity_id AND credit.entry_type='CREDIT'
                AND x.allocated_points<=credit.delta_points AND isfinite(credit.created_at)
                AND credit.created_at<=d.created_at AND isfinite(credit.original_expiry_at)
                AND lot.expires_at=credit.original_expiry_at AND credit.original_expiry_at>d.created_at) IS TRUE) AS valid,
            jsonb_agg(jsonb_build_array(x.credit_entry_id,x.allocated_points,credit.delta_points,
                extract(epoch FROM credit.created_at),extract(epoch FROM lot.expires_at)) ORDER BY x.credit_entry_id) AS entries
        FROM (SELECT * FROM wallet.debit_allocations WHERE debit_entry_id=d.id ORDER BY credit_entry_id LIMIT 501) x
        LEFT JOIN wallet.ledger_entries credit ON credit.id=x.credit_entry_id
        LEFT JOIN wallet.credit_lots lot ON lot.ledger_entry_id=x.credit_entry_id
    ) allocated
    WHERE d.id=p_debit AND d.tenant_id=p_tenant AND d.country=p_country::char(2) AND d.customer_identity_id=p_subject
        AND d.entry_type='DEBIT' AND d.category='CHECKOUT_REDEMPTION' AND d.delta_points=-p_points
        AND d.source_reference=checkout_reference AND d.idempotency_key=command_key
        AND d.reverses_entry_id IS NULL AND d.original_expiry_at IS NULL AND d.request_fingerprint=request_sha256
        AND isfinite(d.created_at) AND d.created_at<=p_cutoff AND d.created_at<p_expires_at
        AND a.points=p_points AND a.source_reference=d.source_reference AND a.idempotency_key=d.idempotency_key
        AND a.request_fingerprint=d.request_fingerprint AND a.expires_at=p_expires_at
        AND allocated.count BETWEEN 1 AND 500 AND allocated.points=p_points AND allocated.valid
        AND NOT EXISTS (SELECT 1 FROM wallet.ledger_entries r WHERE r.reverses_entry_id=d.id)
        AND NOT EXISTS (SELECT 1 FROM wallet.ledger_entries other
            WHERE other.tenant_id=d.tenant_id AND other.country=d.country AND other.customer_identity_id=d.customer_identity_id
                AND other.source_reference=d.source_reference AND other.entry_type='DEBIT' AND other.id<>d.id);
    RETURN fingerprint;
EXCEPTION WHEN lock_not_available THEN RETURN NULL;
END $$;
REVOKE ALL ON FUNCTION wallet.saved_address_checkout_points_debit_fingerprint(uuid,text,uuid,uuid,text,uuid,bigint,timestamptz,timestamptz) FROM PUBLIC;
GRANT USAGE ON SCHEMA wallet TO planext4u_commerce_owner;
GRANT EXECUTE ON FUNCTION wallet.saved_address_checkout_points_debit_fingerprint(uuid,text,uuid,uuid,text,uuid,bigint,timestamptz,timestamptz)
    TO planext4u_commerce_owner;
COMMENT ON FUNCTION wallet.saved_address_checkout_points_debit_fingerprint(uuid,text,uuid,uuid,text,uuid,bigint,timestamptz,timestamptz)
    IS 'Owner digest of a consent-bound Product redemption and original unreversed allocations. NULL means unknown, unsupported or retained.';
RESET ROLE;
