SET ROLE planext4u_commerce_owner;

ALTER FUNCTION commerce.execute_saved_address_erasure(uuid,text,text,text,bigint,uuid,text)
    RENAME TO execute_standalone_saved_address_erasure;
REVOKE EXECUTE ON FUNCTION commerce.execute_standalone_saved_address_erasure(uuid,text,text,text,bigint,uuid,text) FROM planext4u_admin_runtime;
ALTER FUNCTION commerce.saved_address_erasure_ready() RENAME TO standalone_saved_address_erasure_ready;
REVOKE EXECUTE ON FUNCTION commerce.standalone_saved_address_erasure_ready() FROM planext4u_admin_runtime;

ALTER TABLE commerce.saved_address_erasure_receipts
    ADD COLUMN retained_purchase_history boolean NOT NULL DEFAULT false;

CREATE FUNCTION commerce.execute_separable_saved_address_erasure(p_tenant uuid,p_country text,p_subject text,p_change text,p_revision bigint,p_evidence uuid,p_catalog text)
RETURNS text LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    subject_id uuid;
    days integer;
    cutoff timestamptz;
    erased_time timestamptz;
    prior commerce.saved_address_erasure_receipts%ROWTYPE;
    closed_purchases jsonb;
    order_ids uuid[];
    address_ids uuid[];
    replay_ids text[];
    quote_ids uuid[];
    checked_addresses uuid[];
    intent_quote_ids text[];
    intent_order_ids text[];
    place_quote_ids text[];
    redact_ids uuid[]:='{}';
    address_replays integer;
    source_count integer;
    invalid boolean;
    removed integer;
    retired integer;
    redacted integer;
    quote_replays integer;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' OR p_tenant IS NULL OR p_country IS NULL OR p_country NOT IN ('IN','NG')
        OR p_subject IS NULL OR p_subject !~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
        OR p_change IS NULL OR p_change !~ '^change-[a-f0-9]{64}$' OR p_revision IS NULL OR p_revision<=0
        OR p_evidence IS NULL OR p_catalog IS NULL OR p_catalog !~ '^[a-f0-9]{64}$' THEN RETURN 'BLOCKED'; END IF;
    subject_id:=p_subject::uuid;
    IF subject_id='00000000-0000-0000-0000-000000000000'::uuid THEN RETURN 'BLOCKED'; END IF;
    IF admin.scoped_account_erasure_approved(p_tenant,p_country,p_subject,p_change,p_revision,p_evidence,'ERASE_SAVED_ADDRESSES') IS DISTINCT FROM true THEN RETURN 'BLOCKED'; END IF;
    days:=configuration.scoped_account_erasure_retention_days(p_tenant,p_country,p_subject,p_revision,p_evidence,p_catalog,'transaction.saved_addresses');
    IF days IS NULL OR days NOT BETWEEN 0 AND 36500 THEN RETURN 'BLOCKED'; END IF;
    IF NOT pg_try_advisory_xact_lock(hashtextextended('commercialgeo:'||p_tenant::text,0))
        OR NOT pg_try_advisory_xact_lock(hashtextextended('saved-address:'||p_tenant::text||':'||p_country||':'||p_subject,0))
        OR identity.scoped_account_erasure_subject_effective(p_tenant,p_subject) IS DISTINCT FROM true THEN RETURN 'BLOCKED'; END IF;

    SELECT * INTO prior FROM commerce.saved_address_erasure_receipts
        WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=subject_id;
    IF FOUND THEN
        IF (prior.change_id,prior.policy_revision,prior.evidence_id,prior.catalog_fingerprint)
            IS DISTINCT FROM (p_change,p_revision,p_evidence,p_catalog) THEN RETURN 'BLOCKED'; END IF;
        RETURN CASE WHEN prior.retained_purchase_history THEN 'ERASED_RETAINING_HISTORY' ELSE 'ERASED' END;
    END IF;

    closed_purchases:=ordering.saved_address_closed_purchase_links(p_tenant,p_country,subject_id);
    IF closed_purchases IS NULL THEN RETURN 'BLOCKED'; END IF;
    SELECT ARRAY(SELECT jsonb_object_keys(closed_purchases)::uuid) INTO order_ids;
    IF fulfillment.saved_address_closed_deliveries(p_tenant,p_country,order_ids) IS DISTINCT FROM true THEN RETURN 'BLOCKED'; END IF;

    erased_time:=clock_timestamp();
    cutoff:=erased_time-days*interval '24 hours';
    SELECT ARRAY(SELECT id FROM commerce.customer_addresses
        WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=subject_id LIMIT 501) INTO address_ids;
    IF cardinality(address_ids)>500 OR EXISTS (SELECT 1 FROM commerce.customer_addresses
        WHERE id=ANY(address_ids) AND (updated_at>cutoff OR NOT isfinite(updated_at))) THEN RETURN 'BLOCKED'; END IF;
    SELECT count(*),array_agg(address_id),COALESCE(bool_or(
        address_id IS NULL OR address_id !~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
        OR created_at>cutoff OR NOT isfinite(created_at) OR address_replay_retired_at IS NOT NULL),false)
    INTO address_replays,replay_ids,invalid
    FROM (SELECT response_payload->>'id' AS address_id,created_at,address_replay_retired_at FROM commerce.checkout_commands
        WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=subject_id
          AND command_type IN ('ADDRESS_CREATE','ADDRESS_UPDATE') LIMIT 501) AS replays;
    IF address_replays>500 OR invalid THEN RETURN 'BLOCKED'; END IF;

    SELECT ARRAY(SELECT id FROM commerce.checkout_quotes WHERE tenant_id=p_tenant AND country=p_country
        AND customer_identity_id=subject_id LIMIT 501) INTO quote_ids;
    IF cardinality(quote_ids)>500 OR EXISTS (SELECT 1 FROM commerce.checkout_quotes WHERE id=ANY(quote_ids)
        AND (address_retired_at IS NOT NULL OR NOT isfinite(expires_at) OR expires_at>erased_time
          OR NOT commerce.saved_address_quote_can_redact(snapshot,id,erased_time))) THEN RETURN 'BLOCKED'; END IF;

    SELECT ARRAY(SELECT DISTINCT id FROM unnest(address_ids||COALESCE(replay_ids::uuid[],'{}'::uuid[])||
        ARRAY(SELECT (snapshot #>> '{address,id}')::uuid FROM commerce.checkout_quotes WHERE id=ANY(quote_ids))) AS addresses(id)) INTO checked_addresses;
    IF cardinality(checked_addresses)>250
        OR booking.saved_address_history_retained(p_tenant,p_country,subject_id,checked_addresses) IS DISTINCT FROM false
        OR fulfillment.saved_address_routing_retained(p_tenant,p_country,subject_id,checked_addresses) IS DISTINCT FROM false
        OR configuration.saved_address_geography_retained(p_tenant,p_country,subject_id,checked_addresses) IS DISTINCT FROM false THEN RETURN 'BLOCKED'; END IF;

    -- Lock existing recovery rows before checking completion. New intents and
    -- command replays are fenced by the owner scope lock above.
    SELECT count(*),array_agg(quote_id),array_agg(order_id) FILTER (WHERE EXISTS (
        SELECT 1 FROM commerce.checkout_quotes q WHERE q.id=ANY(quote_ids) AND q.id::text=intents.quote_id
          AND q.snapshot #>> '{address,id}'=intents.quote_address_id)),COALESCE(bool_or(
        state<>'COMPLETED' OR next_attempt_at IS NOT NULL OR lease_token IS NOT NULL OR lease_until IS NOT NULL
        OR order_id IS NULL OR payment_id IS NULL OR closed_purchases->>order_id IS DISTINCT FROM payment_id
        OR quote_id IS NULL OR quote_id !~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'),false)
        OR count(DISTINCT order_id)<>count(*)
    INTO source_count,intent_quote_ids,intent_order_ids,invalid
    FROM (SELECT state,next_attempt_at,lease_token,lease_until,progress->>'order_id' AS order_id,
            progress->>'payment_id' AS payment_id,authorized_terms #>> '{Quote,id}' AS quote_id,
            authorized_terms #>> '{Quote,address,id}' AS quote_address_id
        FROM commerce.checkout_place_intents WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=subject_id
        LIMIT 501 FOR UPDATE NOWAIT) AS intents;
    IF source_count>500 OR invalid THEN RETURN 'BLOCKED'; END IF;
    SELECT count(*),COALESCE(bool_or(recovery_next_at IS NOT NULL OR recovery_token IS NOT NULL OR recovery_lease_until IS NOT NULL
        OR closed_purchases->>order_id::text IS DISTINCT FROM payment_id::text),false)
    INTO source_count,invalid
    FROM (SELECT recovery_next_at,recovery_token,recovery_lease_until,order_id,payment_id FROM commerce.checkout_processes
        WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=subject_id AND process_type='CHECKOUT'
        LIMIT 501 FOR UPDATE NOWAIT) AS processes;
    IF source_count>500 OR invalid THEN RETURN 'BLOCKED'; END IF;

    SELECT count(*),array_agg(quote_id),COALESCE(bool_or(order_id IS NULL OR payment_id IS NULL
        OR closed_purchases->>order_id IS DISTINCT FROM payment_id OR quote_id IS NULL
        OR quote_id !~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'),false)
    INTO source_count,place_quote_ids,invalid
    FROM (SELECT response_payload #>> '{order,id}' AS order_id,response_payload #>> '{order,snapshot,payment_id}' AS payment_id,
            response_payload #>> '{quote,id}' AS quote_id
        FROM commerce.checkout_commands WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=subject_id
          AND command_type='PLACE' LIMIT 501) AS places;
    IF source_count>500 OR invalid THEN RETURN 'BLOCKED'; END IF;

    SELECT count(*),COALESCE(bool_or(replay.address_replay_retired_at IS NOT NULL OR NOT EXISTS (
        SELECT 1 FROM commerce.checkout_quotes q WHERE q.id=ANY(quote_ids)
          AND q.id=CASE WHEN replay.response_payload->>'id' ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
            THEN (replay.response_payload->>'id')::uuid END
          AND q.snapshot=replay.response_payload AND q.request_fingerprint=replay.request_fingerprint)),false)
    INTO source_count,invalid
    FROM (SELECT response_payload,request_fingerprint,address_replay_retired_at FROM commerce.checkout_commands
        WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=subject_id AND command_type='QUOTE' LIMIT 501) AS replay;
    IF source_count>500 OR invalid THEN RETURN 'BLOCKED'; END IF;

    -- An expired quote is independently redactable only when every completed
    -- purchase names its own durable quote. Legacy purchase linkage is kept.
    IF NOT EXISTS (SELECT 1 FROM unnest(order_ids) AS orders(id)
        WHERE NOT (id::text=ANY(COALESCE(intent_order_ids,'{}'::text[])))) THEN
        SELECT ARRAY(SELECT q.id FROM commerce.checkout_quotes q WHERE q.id=ANY(quote_ids)
            AND NOT (q.id::text=ANY(COALESCE(intent_quote_ids,'{}'::text[])||COALESCE(place_quote_ids,'{}'::text[])))) INTO redact_ids;
        -- The receipt permanently fences the scope. A known unused copy must
        -- mature before we commit, so it remains eligible on a later retry.
        IF EXISTS (SELECT 1 FROM commerce.checkout_quotes q WHERE q.id=ANY(redact_ids) AND (
            q.expires_at>cutoff OR NOT commerce.saved_address_quote_can_redact(q.snapshot,q.id,cutoff)
            OR NOT EXISTS (SELECT 1 FROM commerce.checkout_commands c
                WHERE c.tenant_id=p_tenant AND c.country=p_country AND c.customer_identity_id=subject_id
                  AND c.command_type='QUOTE' AND c.response_payload->>'id'=q.id::text)
            OR EXISTS (SELECT 1 FROM commerce.checkout_commands c
                WHERE c.tenant_id=p_tenant AND c.country=p_country AND c.customer_identity_id=subject_id
                  AND c.command_type='QUOTE' AND c.response_payload->>'id'=q.id::text
                  AND (c.created_at>cutoff OR NOT isfinite(c.created_at))))) THEN RETURN 'BLOCKED'; END IF;
    END IF;
    IF cardinality(address_ids)+address_replays+cardinality(redact_ids)=0 THEN RETURN 'BLOCKED'; END IF;

    DELETE FROM commerce.customer_addresses WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=subject_id;
    GET DIAGNOSTICS removed = ROW_COUNT;
    UPDATE commerce.checkout_commands SET response_payload='{}',request_fingerprint=repeat('0',64),address_replay_retired_at=erased_time
        WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=subject_id AND command_type IN ('ADDRESS_CREATE','ADDRESS_UPDATE');
    GET DIAGNOSTICS retired = ROW_COUNT;
    UPDATE commerce.checkout_quotes SET snapshot=snapshot-'address',address_retired_at=erased_time WHERE id=ANY(redact_ids);
    GET DIAGNOSTICS redacted = ROW_COUNT;
    UPDATE commerce.checkout_commands SET response_payload=response_payload-'address',request_fingerprint=repeat('0',64),address_replay_retired_at=erased_time
        WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=subject_id AND command_type='QUOTE'
          AND response_payload->>'id'=ANY(redact_ids::text[]);
    GET DIAGNOSTICS quote_replays = ROW_COUNT;
    IF removed<>cardinality(address_ids) OR retired<>address_replays OR redacted<>cardinality(redact_ids) OR quote_replays<redacted
        THEN RAISE EXCEPTION 'saved address erasure inventory changed'; END IF;
    INSERT INTO commerce.saved_address_erasure_receipts(tenant_id,country,customer_identity_id,change_id,policy_revision,evidence_id,catalog_fingerprint,
        retention_days,addresses_removed,address_replays_retired,quote_addresses_redacted,quote_replays_retired,erased_at,retained_purchase_history)
    VALUES(p_tenant,p_country,subject_id,p_change,p_revision,p_evidence,p_catalog,days,removed,retired,redacted,quote_replays,erased_time,true);
    RETURN 'ERASED_RETAINING_HISTORY';
EXCEPTION WHEN lock_not_available THEN RETURN 'BLOCKED';
END $$;
REVOKE ALL ON FUNCTION commerce.execute_separable_saved_address_erasure(uuid,text,text,text,bigint,uuid,text) FROM PUBLIC;

CREATE FUNCTION commerce.execute_saved_address_erasure(p_tenant uuid,p_country text,p_subject text,p_change text,p_revision bigint,p_evidence uuid,p_catalog text)
RETURNS text LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE outcome text;
BEGIN
    outcome:=commerce.execute_separable_saved_address_erasure(p_tenant,p_country,p_subject,p_change,p_revision,p_evidence,p_catalog);
    IF outcome='BLOCKED' THEN
        RETURN commerce.execute_standalone_saved_address_erasure(p_tenant,p_country,p_subject,p_change,p_revision,p_evidence,p_catalog);
    END IF;
    RETURN outcome;
END $$;
REVOKE ALL ON FUNCTION commerce.execute_saved_address_erasure(uuid,text,text,text,bigint,uuid,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION commerce.execute_saved_address_erasure(uuid,text,text,text,bigint,uuid,text) TO planext4u_admin_runtime;

CREATE FUNCTION commerce.saved_address_erasure_status(p_tenant uuid,p_country text,p_change text)
RETURNS text LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT CASE WHEN retained_purchase_history THEN 'ERASED_RETAINING_HISTORY' ELSE 'ERASED' END
    FROM commerce.saved_address_erasure_receipts WHERE tenant_id=p_tenant AND country=p_country AND change_id=p_change;
$$;
REVOKE ALL ON FUNCTION commerce.saved_address_erasure_status(uuid,text,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION commerce.saved_address_erasure_status(uuid,text,text) TO planext4u_admin_runtime;

CREATE FUNCTION commerce.saved_address_erasure_ready()
RETURNS boolean LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT commerce.standalone_saved_address_erasure_ready()
        AND COALESCE(has_function_privilege(current_user,to_regprocedure('ordering.saved_address_closed_purchase_links(uuid,text,uuid)'),'EXECUTE'),false)
        AND COALESCE(has_function_privilege(current_user,to_regprocedure('fulfillment.saved_address_closed_deliveries(uuid,text,uuid[])'),'EXECUTE'),false);
$$;
REVOKE ALL ON FUNCTION commerce.saved_address_erasure_ready() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION commerce.saved_address_erasure_ready() TO planext4u_admin_runtime;
RESET ROLE;
