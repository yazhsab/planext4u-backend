SET ROLE planext4u_wallet_owner;

CREATE INDEX saved_address_cash_funding_reversal
    ON wallet.cash_ledger_entries(topup_id) WHERE entry_type='FUNDING_REVERSAL';

-- Booking supplies its original reviewed tender. Only wallet-owned typed
-- records establish the debit and the health of its pooled funding.
CREATE FUNCTION wallet.saved_address_booking_cash_debit_closed(
    p_tenant uuid,p_country text,p_subject uuid,p_booking uuid,p_reservation uuid,p_debit uuid,
    p_amount bigint,p_currency text,p_expires_at timestamptz
) RETURNS boolean LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    account_balance bigint;
    account_revision bigint;
    topup_ids uuid[];
    topup wallet.cash_topup_intents%ROWTYPE;
    ledger_count integer;
    funding_count integer;
    debit_count integer;
    ledger_balance numeric;
    ledger_valid boolean;
    reservation_count integer;
    committed_count integer;
    reserved_minor numeric;
    reservations_valid boolean;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' OR current_setting('transaction_read_only')<>'off'
        OR p_tenant IS NULL OR p_subject IS NULL OR p_booking IS NULL OR p_reservation IS NULL OR p_debit IS NULL
        OR '00000000-0000-0000-0000-000000000000'::uuid IN (p_tenant,p_subject,p_booking,p_reservation,p_debit)
        OR p_amount IS NULL OR p_amount NOT BETWEEN 1 AND 9007199254740991
        OR p_expires_at IS NULL OR NOT isfinite(p_expires_at)
        OR NOT COALESCE((p_country='IN' AND p_currency='INR') OR (p_country='NG' AND p_currency='NGN'),false)
        THEN RETURN false; END IF;

    -- Wallet operations acquire the account lock before taking the shared
    -- country lock. Try both even when the caller already holds the country
    -- lock, so a waiting wallet or payment transaction can finish on retry.
    IF NOT pg_try_advisory_xact_lock(hashtextextended('cash-wallet:'||p_tenant::text||':'||p_country||':'||p_subject::text,0))
        THEN RETURN false; END IF;
    IF NOT pg_try_advisory_xact_lock(hashtextextended('franchise:'||p_tenant::text||':'||p_country,0))
        THEN RETURN false; END IF;

    SELECT balance_minor,revision INTO account_balance,account_revision FROM wallet.cash_accounts
        WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=p_subject AND currency=p_currency
          AND isfinite(updated_at) FOR UPDATE NOWAIT;
    IF NOT FOUND OR account_balance<0 THEN RETURN false; END IF;

    PERFORM 1 FROM wallet.cash_reservations r
        JOIN wallet.cash_reservation_authorizations a ON a.reservation_id=r.id
            AND a.tenant_id=r.tenant_id AND a.country=r.country AND a.customer_identity_id=r.customer_identity_id
        JOIN wallet.cash_ledger_entries d ON d.reservation_id=r.id
            AND d.tenant_id=r.tenant_id AND d.country=r.country AND d.customer_identity_id=r.customer_identity_id
        WHERE r.id=p_reservation AND r.tenant_id=p_tenant AND r.country=p_country AND r.customer_identity_id=p_subject
          AND r.source_kind='BOOKING' AND r.source_reference=p_booking::text
          AND r.amount_minor=p_amount AND r.currency=p_currency AND r.state='COMMITTED'
          AND a.expires_at=p_expires_at AND a.created_at=r.created_at
          AND d.id=p_debit AND d.entry_type='DEBIT' AND d.currency=p_currency AND d.delta_minor=-p_amount
          AND d.source_kind=r.source_kind AND d.source_reference=r.source_reference
          AND isfinite(r.created_at) AND isfinite(d.created_at) AND isfinite(r.updated_at)
          AND r.created_at<=d.created_at AND d.created_at<=r.updated_at AND d.created_at<p_expires_at
          AND NOT EXISTS (SELECT 1 FROM wallet.cash_ledger_entries refunded
              WHERE refunded.debit_entry_id=d.id AND refunded.entry_type='REFUND')
        FOR UPDATE OF r NOWAIT;
    IF NOT FOUND THEN RETURN false; END IF;

    SELECT ARRAY(SELECT id FROM wallet.cash_topup_intents WHERE tenant_id=p_tenant AND country=p_country
        AND customer_identity_id=p_subject LIMIT 65 FOR UPDATE NOWAIT) INTO topup_ids;
    IF cardinality(topup_ids) NOT BETWEEN 1 AND 64 THEN RETURN false; END IF;

    -- A partial ledger cannot establish the pool balance. Check the complete
    -- bounded account history, every debit/refund link and backed reservations.
    WITH ledger AS MATERIALIZED (
        SELECT id,sequence,entry_type,delta_minor,balance_after_minor,source_kind,source_reference,
               topup_id,reservation_id,debit_entry_id,created_at
        FROM wallet.cash_ledger_entries WHERE tenant_id=p_tenant AND country=p_country
            AND customer_identity_id=p_subject AND currency=p_currency LIMIT 1001
    ), reservations AS MATERIALIZED (
        SELECT id,state,amount_minor,source_kind,source_reference,created_at,updated_at
        FROM wallet.cash_reservations WHERE tenant_id=p_tenant AND country=p_country
            AND customer_identity_id=p_subject AND currency=p_currency LIMIT 1001
    ), running AS (
        SELECT l.*,sum(delta_minor) OVER (ORDER BY sequence ROWS UNBOUNDED PRECEDING) AS running_minor FROM ledger l
    )
    SELECT count(*),count(*) FILTER (WHERE e.entry_type='FUNDING'),count(*) FILTER (WHERE e.entry_type='DEBIT'),
           COALESCE(sum(e.delta_minor),0),
           COALESCE(bool_and((isfinite(e.created_at) AND e.running_minor=e.balance_after_minor
               AND e.running_minor BETWEEN 0 AND 9007199254740991
               AND CASE e.entry_type
                   WHEN 'FUNDING' THEN e.topup_id=ANY(topup_ids) AND e.source_kind='CASH_TOPUP' AND e.source_reference=e.topup_id::text
                   WHEN 'DEBIT' THEN r.id IS NOT NULL AND r.state='COMMITTED'
                       AND r.amount_minor::numeric=-e.delta_minor::numeric AND r.source_kind=e.source_kind
                       AND r.source_reference=e.source_reference AND r.created_at<=e.created_at AND e.created_at<=r.updated_at
                   WHEN 'REFUND' THEN d.id IS NOT NULL AND d.entry_type='DEBIT' AND d.sequence<e.sequence
                       AND d.source_kind=e.source_kind AND d.source_reference=e.source_reference
                   ELSE false END) IS TRUE),false)
           AND NOT EXISTS (SELECT 1 FROM ledger refund JOIN ledger debit ON debit.id=refund.debit_entry_id
               WHERE refund.entry_type='REFUND' GROUP BY refund.debit_entry_id,debit.delta_minor
               HAVING sum(refund.delta_minor)>-debit.delta_minor::numeric),
           (SELECT count(*) FROM reservations),
           (SELECT count(*) FROM reservations WHERE state='COMMITTED'),
           (SELECT COALESCE(sum(amount_minor),0) FROM reservations WHERE state='RESERVED'),
           (SELECT COALESCE(bool_and(amount_minor BETWEEN 1 AND 9007199254740991
               AND isfinite(created_at) AND isfinite(updated_at) AND created_at<=updated_at),false) FROM reservations)
    INTO ledger_count,funding_count,debit_count,ledger_balance,ledger_valid,
         reservation_count,committed_count,reserved_minor,reservations_valid
    FROM running e LEFT JOIN reservations r ON r.id=e.reservation_id LEFT JOIN ledger d ON d.id=e.debit_entry_id;
    IF ledger_count NOT BETWEEN 2 AND 1000 OR reservation_count NOT BETWEEN 1 AND 1000
        OR account_revision<>ledger_count OR ledger_balance<>account_balance OR reserved_minor>account_balance
        OR funding_count<>cardinality(topup_ids) OR debit_count<>committed_count
        OR NOT ledger_valid OR NOT reservations_valid THEN RETURN false; END IF;

    IF NOT has_schema_privilege(current_user,'payment','USAGE') THEN RETURN false; END IF;
    IF to_regprocedure('payment.saved_address_cash_topup_funding_closed(uuid,text,uuid,uuid,uuid,text,bigint,text,timestamp with time zone)')
        IS NULL THEN RETURN false; END IF;
    FOR topup IN SELECT * FROM wallet.cash_topup_intents WHERE id=ANY(topup_ids) ORDER BY id LOOP
        -- This scope covers fully retained, acknowledged funding only.
        IF topup.state<>'CREDITED' OR topup.currency<>p_currency OR topup.payment_id IS NULL
            OR topup.credited_minor<>topup.amount_minor OR topup.refunded_minor<>0 OR topup.refund_authorized_minor<>0
            OR topup.next_attempt_at IS NOT NULL OR NOT isfinite(topup.created_at)
            OR NOT isfinite(topup.expires_at) OR NOT isfinite(topup.updated_at)
            OR topup.created_at>=topup.expires_at OR topup.created_at>topup.updated_at
            OR NOT EXISTS (SELECT 1 FROM wallet.cash_ledger_entries credit WHERE credit.topup_id=topup.id
                AND credit.entry_type='FUNDING' AND credit.tenant_id=p_tenant AND credit.country=p_country
                AND credit.customer_identity_id=p_subject AND credit.currency=p_currency
                AND credit.source_kind='CASH_TOPUP' AND credit.source_reference=topup.id::text
                AND credit.delta_minor=topup.credited_minor AND credit.created_at BETWEEN topup.created_at AND topup.updated_at)
            OR EXISTS (SELECT 1 FROM wallet.cash_ledger_entries reversal
                WHERE reversal.topup_id=topup.id AND reversal.entry_type='FUNDING_REVERSAL')
            THEN RETURN false; END IF;
        IF payment.saved_address_cash_topup_funding_closed(p_tenant,p_country,p_subject,topup.id,topup.payment_id,
            topup.payment_method,topup.amount_minor,topup.currency::text,topup.expires_at) IS DISTINCT FROM true
            THEN RETURN false; END IF;
    END LOOP;
    RETURN true;
EXCEPTION WHEN lock_not_available THEN RETURN false;
END $$;
REVOKE ALL ON FUNCTION wallet.saved_address_booking_cash_debit_closed(uuid,text,uuid,uuid,uuid,uuid,bigint,text,timestamptz) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION wallet.saved_address_booking_cash_debit_closed(uuid,text,uuid,uuid,uuid,uuid,bigint,text,timestamptz) TO planext4u_booking_owner;
RESET ROLE;
