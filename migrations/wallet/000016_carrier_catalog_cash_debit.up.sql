SET ROLE planext4u_wallet_owner;

-- Stable original purchase proof with live pool eligibility. Unrelated valid
-- wallet activity may change balances without changing this debit proof.
CREATE FUNCTION wallet.verify_carrier_catalog_cash_debit(
    p_tenant uuid,p_country text,p_subject uuid,p_intent uuid,p_client_key text,p_reservation uuid,p_debit uuid,
    p_amount bigint,p_currency text,p_expires_at timestamptz,p_cutoff timestamptz
) RETURNS text LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    checkout_reference text;
    expiry_utc timestamp;
    expiry_rfc3339 text;
    zero_byte bytea:=decode('00','hex');
    command_suffix text;
    reserve_fingerprint text;
    commit_fingerprint text;
    purchase_history jsonb;
    account_balance bigint;
    account_revision bigint;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' OR current_setting('transaction_read_only')<>'off'
        OR ('00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[p_tenant,p_subject,p_intent,p_reservation,p_debit])) IS NOT TRUE
        OR (p_client_key ~ '^[A-Za-z0-9._:-]{16,128}$') IS NOT TRUE
        OR p_amount IS NULL OR p_amount NOT BETWEEN 1 AND 9007199254740991
        OR (isfinite(p_expires_at) AND isfinite(p_cutoff) AND p_cutoff<=clock_timestamp()) IS NOT TRUE
        OR NOT COALESCE((p_country='IN' AND p_currency='INR') OR (p_country='NG' AND p_currency='NGN'),false)
        THEN RETURN NULL; END IF;

    -- Wallet operations acquire the account lock before taking the shared
    -- country lock. Try both even when the caller already holds the country
    -- lock, so a waiting wallet or payment transaction can finish on retry.
    IF NOT pg_try_advisory_xact_lock(hashtextextended('cash-wallet:'||p_tenant::text||':'||p_country||':'||p_subject::text,0))
        THEN RETURN NULL; END IF;
    IF NOT pg_try_advisory_xact_lock(hashtextextended('franchise:'||p_tenant::text||':'||p_country,0))
        THEN RETURN NULL; END IF;

    SELECT balance_minor,revision INTO account_balance,account_revision FROM wallet.cash_accounts
        WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=p_subject AND currency=p_currency
          AND isfinite(updated_at) FOR UPDATE NOWAIT;
    IF NOT FOUND OR account_balance<0 THEN RETURN NULL; END IF;

    checkout_reference:='checkout-'||left(encode(sha256(convert_to(p_tenant::text,'UTF8')||zero_byte||
        convert_to(p_country,'UTF8')||zero_byte||convert_to(p_subject::text,'UTF8')||zero_byte||
        convert_to(p_client_key,'UTF8')),'hex'),16);
    command_suffix:=left(encode(sha256(convert_to(p_intent::text,'UTF8')),'hex'),16);
    expiry_utc:=p_expires_at AT TIME ZONE 'UTC';
    IF extract(year FROM expiry_utc) NOT BETWEEN 1 AND 9999 THEN RETURN NULL; END IF;
    expiry_rfc3339:=to_char(expiry_utc,'YYYY-MM-DD"T"HH24:MI:SS')||
        COALESCE('.'||NULLIF(rtrim(to_char(expiry_utc,'US'),'0'),''),'')||'Z';
    -- These canonical values use the original Go JSON field order with no
    -- whitespace. The variables are fixed-format UUIDs, references and money.
    reserve_fingerprint:=encode(sha256(convert_to(format(
        '["RESERVE_BEFORE",{"kind":"CATALOG","id":"%s"},{"amount_minor":%s,"currency":"%s"},"%s"]',
        checkout_reference,p_amount,p_currency,expiry_rfc3339),'UTF8')),'hex');
    commit_fingerprint:=encode(sha256(convert_to(format('["COMMIT_BEFORE","%s","%s"]',p_reservation,expiry_rfc3339),'UTF8')),'hex');

    SELECT jsonb_build_array(r.id,d.id,r.amount_minor,r.currency,extract(epoch FROM r.created_at),
        extract(epoch FROM r.updated_at),extract(epoch FROM a.expires_at),
        reserve_cmd.fingerprint,reserve_cmd.result,commit_cmd.fingerprint,commit_cmd.result)
    INTO purchase_history
    FROM wallet.cash_reservations r
        JOIN wallet.cash_reservation_authorizations a ON a.reservation_id=r.id
            AND a.tenant_id=r.tenant_id AND a.country=r.country AND a.customer_identity_id=r.customer_identity_id
        JOIN wallet.cash_ledger_entries d ON d.reservation_id=r.id
            AND d.tenant_id=r.tenant_id AND d.country=r.country AND d.customer_identity_id=r.customer_identity_id
        JOIN wallet.cash_commands reserve_cmd ON reserve_cmd.tenant_id=r.tenant_id AND reserve_cmd.country=r.country
            AND reserve_cmd.customer_identity_id=r.customer_identity_id AND reserve_cmd.idempotency_key='place-cash-reserve-'||command_suffix
        JOIN wallet.cash_commands commit_cmd ON commit_cmd.tenant_id=r.tenant_id AND commit_cmd.country=r.country
            AND commit_cmd.customer_identity_id=r.customer_identity_id AND commit_cmd.idempotency_key='place-cash-commit-'||command_suffix
        WHERE r.id=p_reservation AND r.tenant_id=p_tenant AND r.country=p_country AND r.customer_identity_id=p_subject
          AND r.source_kind='CATALOG' AND r.source_reference=checkout_reference
          AND r.amount_minor=p_amount AND r.currency=p_currency AND r.state='COMMITTED'
          AND a.expires_at=p_expires_at AND a.created_at=r.created_at
          AND d.id=p_debit AND d.entry_type='DEBIT' AND d.currency=p_currency AND d.delta_minor=-p_amount
          AND d.source_kind=r.source_kind AND d.source_reference=r.source_reference
          AND reserve_cmd.fingerprint=reserve_fingerprint AND commit_cmd.fingerprint=commit_fingerprint
          AND reserve_cmd.result=jsonb_build_object('id',r.id,'source',jsonb_build_object('kind','CATALOG','id',checkout_reference),
              'amount',jsonb_build_object('amount_minor',p_amount,'currency',p_currency),'state','RESERVED','authorized_until',expiry_rfc3339)
          AND commit_cmd.result->>'id'=d.id::text AND commit_cmd.result->>'reservation_id'=r.id::text
          AND commit_cmd.result->>'type'='DEBIT' AND commit_cmd.result->>'currency'=p_currency
          AND commit_cmd.result->'source'=reserve_cmd.result->'source' AND commit_cmd.result->'delta_minor'=to_jsonb(-p_amount)
          AND isfinite(reserve_cmd.created_at) AND reserve_cmd.created_at BETWEEN r.created_at AND d.created_at
          AND isfinite(commit_cmd.created_at) AND commit_cmd.created_at BETWEEN d.created_at AND p_cutoff
          AND isfinite(r.created_at) AND isfinite(d.created_at) AND isfinite(r.updated_at)
          AND r.created_at<=d.created_at AND d.created_at<=r.updated_at AND r.updated_at<=p_cutoff AND d.created_at<p_expires_at
          AND NOT EXISTS (SELECT 1 FROM wallet.cash_ledger_entries refunded
              WHERE refunded.debit_entry_id=d.id AND refunded.entry_type='REFUND')
        FOR UPDATE OF r NOWAIT;
    IF NOT FOUND THEN RETURN NULL; END IF;

    IF EXISTS (SELECT 1 FROM wallet.cash_finance_accounts a
        WHERE a.tenant_id=p_tenant AND a.country=p_country AND a.customer_identity_id=p_subject AND a.currency=p_currency
        AND (a.balance_minor<0 OR a.balance_minor<>a.ledger_minor OR a.funding_ledger_minor<>a.funded_minor))
        OR account_revision<>(SELECT count(*) FROM wallet.cash_ledger_entries
            WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=p_subject AND currency=p_currency)
        OR account_balance<(SELECT COALESCE(sum(amount_minor),0) FROM wallet.cash_reservations
            WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=p_subject AND currency=p_currency AND state='RESERVED')
        OR EXISTS (SELECT 1 FROM wallet.cash_funding_requirements t
            LEFT JOIN payment.cash_wallet_funding_facts p ON p.id=t.payment_id AND p.tenant_id=t.tenant_id
                AND p.country=t.country AND p.customer_identity_id=t.customer_identity_id
            LEFT JOIN payment.hosted_initialization_authority h ON h.payment_id=t.payment_id
                AND h.tenant_id=t.tenant_id AND h.country=t.country AND h.customer_identity_id=t.customer_identity_id
            WHERE t.tenant_id=p_tenant AND t.country=p_country AND t.customer_identity_id=p_subject AND t.currency=p_currency
                AND (p.id IS NULL OR h.payment_id IS NULL OR h.expires_at<>t.expires_at
                    OR p.order_reference<>'cash-topup-'||t.topup_id::text OR p.method<>t.payment_method
                    OR p.amount_minor<>t.amount_minor OR p.currency<>t.currency OR p.refunded_minor<>t.refunded_minor
                    OR p.pending_refund_minor>0 OR p.status NOT IN ('CAPTURED','RECONCILED','REFUNDED')
                    OR t.state='REQUIRES_REVIEW')) THEN RETURN NULL; END IF;
    RETURN encode(sha256(convert_to(jsonb_build_array('carrier-catalog-cash-debit-v1',p_tenant,p_country,p_subject,
        p_intent,p_client_key,p_reservation,p_debit,p_amount,p_currency,extract(epoch FROM p_expires_at),purchase_history)::text,'UTF8')),'hex');
EXCEPTION WHEN lock_not_available THEN RETURN NULL;
END $$;
REVOKE ALL ON FUNCTION wallet.verify_carrier_catalog_cash_debit(uuid,text,uuid,uuid,text,uuid,uuid,bigint,text,timestamptz,timestamptz) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION wallet.verify_carrier_catalog_cash_debit(uuid,text,uuid,uuid,text,uuid,uuid,bigint,text,timestamptz,timestamptz)
    TO planext4u_commerce_owner;
CREATE FUNCTION wallet.carrier_catalog_cash_debit_ready() RETURNS boolean
LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT COALESCE(has_schema_privilege('payment','USAGE')
        AND has_table_privilege(to_regclass('payment.cash_wallet_funding_facts'),'SELECT')
        AND has_table_privilege(to_regclass('payment.hosted_initialization_authority'),'SELECT'),false)
$$;
REVOKE ALL ON FUNCTION wallet.carrier_catalog_cash_debit_ready() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION wallet.carrier_catalog_cash_debit_ready() TO planext4u_commerce_owner;
RESET ROLE;
