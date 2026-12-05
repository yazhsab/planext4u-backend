SET ROLE planext4u_wallet_owner;

-- pgx encodes binary timestamps by truncating nanoseconds to microseconds.
-- JSON retains the original RFC3339Nano value; trim before PostgreSQL parses
-- it, since the text parser would round the seventh fractional digit instead.
CREATE FUNCTION wallet.carrier_retained_receipt_time(value text) RETURNS timestamptz
LANGUAGE sql IMMUTABLE SET search_path=pg_catalog AS $$
    SELECT CASE WHEN value ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,9})?(Z|[+-][0-9]{2}:[0-9]{2})$'
        AND pg_input_is_valid(value,'timestamptz')
        THEN regexp_replace(value,'(\.[0-9]{6})[0-9]+(Z|[+-][0-9]{2}:[0-9]{2})$','\1\2')::timestamptz END
$$;
REVOKE ALL ON FUNCTION wallet.carrier_retained_receipt_time(text) FROM PUBLIC;

-- Retained eligibility validates all refund effects without changing the original purchase digest.
CREATE FUNCTION wallet.verify_carrier_retained_points_debit(
    p_tenant uuid,p_country text,p_subject uuid,p_intent uuid,p_client_key text,p_debit uuid,
    p_points bigint,p_expires_at timestamptz,p_cutoff timestamptz,p_refunds jsonb
) RETURNS text LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    checkout_reference text;
    refund record; refund_total numeric:=0;
    command_key text;
    expiry_utc timestamp;
    expiry_rfc3339 text;
    request_sha256 text;
    zero_byte bytea:=decode('00','hex');
    fingerprint text;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
       OR ('00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[p_tenant,p_subject,p_intent,p_debit])) IS NOT TRUE
       OR p_country IS DISTINCT FROM 'IN'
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

    IF jsonb_typeof(p_refunds) IS DISTINCT FROM 'array' THEN RETURN NULL; END IF;
    IF jsonb_array_length(p_refunds)>1250 OR EXISTS (SELECT 1 FROM jsonb_array_elements(p_refunds) x
        WHERE (jsonb_typeof(x)='object' AND x->>'key' ~ '^[A-Za-z0-9._:-]{1,128}$'
            AND x->>'source_reference' ~ '^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$'
            AND jsonb_typeof(x->'points')='number' AND x->>'points' ~ '^[1-9][0-9]{0,15}$'
            AND (x->>'points')::numeric<=9007199254740991) IS NOT TRUE)
        OR (SELECT count(DISTINCT x->>'key') FROM jsonb_array_elements(p_refunds) x)<>jsonb_array_length(p_refunds)
    THEN RETURN NULL; END IF;
    SELECT COALESCE(sum((x->>'points')::numeric),0) INTO refund_total FROM jsonb_array_elements(p_refunds) x;
    IF refund_total>p_points OR (SELECT count(*) FROM wallet.ledger_entries WHERE reverses_entry_id=p_debit)<>jsonb_array_length(p_refunds)
    THEN RETURN NULL; END IF;
    FOR refund IN SELECT x->>'key' AS key,x->>'source_reference' AS source_reference,(x->>'points')::bigint AS points
        FROM jsonb_array_elements(p_refunds) x LOOP
        IF NOT EXISTS (SELECT 1 FROM wallet.ledger_entries r JOIN wallet.ledger_entries d ON d.id=r.reverses_entry_id
            WHERE r.reverses_entry_id=p_debit AND (r.tenant_id,r.country,r.customer_identity_id)=(p_tenant,p_country::char(2),p_subject)
            AND r.entry_type='REVERSAL' AND r.category='ORDER_REFUND' AND r.idempotency_key=refund.key
            AND r.source_reference=refund.source_reference AND r.delta_points=refund.points
            AND r.request_fingerprint=encode(sha256(convert_to('partial-refund','UTF8')||zero_byte||convert_to(p_debit::text,'UTF8')
                ||zero_byte||convert_to(refund.source_reference,'UTF8')||zero_byte||convert_to(refund.points::text,'UTF8')),'hex')
            AND isfinite(r.created_at) AND r.created_at BETWEEN d.created_at AND p_cutoff
            AND isfinite(r.original_expiry_at)) THEN RETURN NULL; END IF;
    END LOOP;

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
        SELECT count(*) AS count,sum(x.allocated_points) AS points,sum(x.refunded_points) AS refunded,
            bool_and((x.refunded_points BETWEEN 0 AND x.allocated_points AND credit.tenant_id=d.tenant_id AND credit.country=d.country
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
        AND allocated.count BETWEEN 1 AND 500 AND allocated.points=p_points AND allocated.refunded=refund_total AND allocated.valid
        AND NOT EXISTS (SELECT 1 FROM wallet.ledger_entries other
            WHERE other.tenant_id=d.tenant_id AND other.country=d.country AND other.customer_identity_id=d.customer_identity_id
                AND other.source_reference=d.source_reference AND other.entry_type='DEBIT' AND other.id<>d.id);
    RETURN fingerprint;
EXCEPTION WHEN lock_not_available THEN RETURN NULL;
END $$;
CREATE FUNCTION wallet.verify_carrier_retained_cash_debit(
    p_tenant uuid,p_country text,p_subject uuid,p_intent uuid,p_client_key text,p_reservation uuid,p_debit uuid,
    p_amount bigint,p_currency text,p_expires_at timestamptz,p_cutoff timestamptz,p_refunds jsonb
) RETURNS text LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    checkout_reference text;
    refund record; refund_total numeric:=0;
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
        OR (p_country='IN' AND p_currency='INR') IS NOT TRUE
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
        FOR UPDATE OF r NOWAIT;
    IF NOT FOUND THEN RETURN NULL; END IF;

    IF jsonb_typeof(p_refunds) IS DISTINCT FROM 'array' THEN RETURN NULL; END IF;
    IF jsonb_array_length(p_refunds)>1250 OR EXISTS (SELECT 1 FROM jsonb_array_elements(p_refunds) x
        WHERE (jsonb_typeof(x)='object' AND x->>'key' ~ '^[A-Za-z0-9._:-]{1,128}$'
            AND jsonb_typeof(x->'minor')='number' AND x->>'minor' ~ '^[1-9][0-9]{0,15}$'
            AND (x->>'minor')::numeric<=9007199254740991) IS NOT TRUE)
        OR (SELECT count(DISTINCT x->>'key') FROM jsonb_array_elements(p_refunds) x)<>jsonb_array_length(p_refunds)
    THEN RETURN NULL; END IF;
    SELECT COALESCE(sum((x->>'minor')::numeric),0) INTO refund_total FROM jsonb_array_elements(p_refunds) x;
    IF refund_total>p_amount OR (SELECT count(*) FROM wallet.cash_ledger_entries WHERE debit_entry_id=p_debit)<>jsonb_array_length(p_refunds)
    THEN RETURN NULL; END IF;
    FOR refund IN SELECT x->>'key' AS key,(x->>'minor')::bigint AS minor FROM jsonb_array_elements(p_refunds) x LOOP
        IF NOT EXISTS (SELECT 1 FROM wallet.cash_ledger_entries r JOIN wallet.cash_ledger_entries d ON d.id=r.debit_entry_id
            JOIN wallet.cash_commands c ON (c.tenant_id,c.country,c.customer_identity_id,c.idempotency_key)
                =(r.tenant_id,r.country,r.customer_identity_id,refund.key)
            WHERE r.debit_entry_id=p_debit AND (r.tenant_id,r.country,r.customer_identity_id)=(p_tenant,p_country::char(2),p_subject)
            AND r.entry_type='REFUND' AND r.currency=p_currency AND r.delta_minor=refund.minor
            AND r.source_kind='CATALOG' AND r.source_reference=checkout_reference AND r.topup_id IS NULL AND r.reservation_id IS NULL
            AND c.fingerprint=encode(sha256(convert_to(format(
                '["REFUND","%s",{"kind":"CATALOG","id":"%s"},{"amount_minor":%s,"currency":"%s"}]',
                p_debit,checkout_reference,refund.minor,p_currency),'UTF8')),'hex')
            AND c.result->>'id'=r.id::text AND c.result->>'type'='REFUND' AND c.result->>'currency'=p_currency
            AND c.result->'delta_minor'=to_jsonb(refund.minor) AND c.result->>'debit_entry_id'=p_debit::text
            AND c.result->'balance_after_minor'=to_jsonb(r.balance_after_minor)
            AND c.result->'source'=jsonb_build_object('kind','CATALOG','id',checkout_reference)
            AND wallet.carrier_retained_receipt_time(c.result->>'created_at')=r.created_at
            AND (SELECT count(*) FROM wallet.cash_commands other WHERE (other.tenant_id,other.country,other.customer_identity_id)
                =(r.tenant_id,r.country,r.customer_identity_id) AND other.result->>'id'=r.id::text)=1
            AND isfinite(r.created_at) AND r.created_at BETWEEN d.created_at AND p_cutoff
            AND isfinite(c.created_at) AND c.created_at BETWEEN r.created_at AND p_cutoff) THEN RETURN NULL; END IF;
    END LOOP;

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
REVOKE ALL ON FUNCTION wallet.verify_carrier_retained_points_debit(uuid,text,uuid,uuid,text,uuid,bigint,timestamptz,timestamptz,jsonb) FROM PUBLIC;
REVOKE ALL ON FUNCTION wallet.verify_carrier_retained_cash_debit(uuid,text,uuid,uuid,text,uuid,uuid,bigint,text,timestamptz,timestamptz,jsonb) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION wallet.verify_carrier_retained_points_debit(uuid,text,uuid,uuid,text,uuid,bigint,timestamptz,timestamptz,jsonb),
    wallet.verify_carrier_retained_cash_debit(uuid,text,uuid,uuid,text,uuid,uuid,bigint,text,timestamptz,timestamptz,jsonb) TO planext4u_commerce_owner;
RESET ROLE;
