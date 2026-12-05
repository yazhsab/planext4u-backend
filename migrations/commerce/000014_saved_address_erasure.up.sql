SET ROLE planext4u_commerce_owner;

CREATE TABLE commerce.saved_address_erasure_receipts (
    tenant_id uuid NOT NULL,
    country text NOT NULL CHECK (country IN ('IN','NG')),
    customer_identity_id uuid NOT NULL,
    change_id text NOT NULL UNIQUE CHECK (change_id ~ '^change-[a-f0-9]{64}$'),
    policy_revision bigint NOT NULL CHECK (policy_revision > 0),
    evidence_id uuid NOT NULL,
    catalog_fingerprint text NOT NULL CHECK (catalog_fingerprint ~ '^[a-f0-9]{64}$'),
    retention_days integer NOT NULL CHECK (retention_days BETWEEN 0 AND 36500),
    addresses_removed integer NOT NULL CHECK (addresses_removed BETWEEN 0 AND 500),
    address_replays_retired integer NOT NULL CHECK (address_replays_retired BETWEEN 0 AND 500),
    quote_addresses_redacted integer NOT NULL CHECK (quote_addresses_redacted BETWEEN 0 AND 500),
    quote_replays_retired integer NOT NULL CHECK (quote_replays_retired BETWEEN 0 AND 500),
    erased_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (tenant_id,country,customer_identity_id),
    CHECK (addresses_removed + address_replays_retired + quote_addresses_redacted > 0)
);
REVOKE ALL ON commerce.saved_address_erasure_receipts FROM PUBLIC;

CREATE FUNCTION commerce.saved_address_erased(p_tenant uuid,p_country text,p_subject uuid)
RETURNS boolean LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT EXISTS (SELECT 1 FROM commerce.saved_address_erasure_receipts
        WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=p_subject);
$$;
REVOKE ALL ON FUNCTION commerce.saved_address_erased(uuid,text,uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION commerce.saved_address_erased(uuid,text,uuid) TO planext4u_commerce_runtime,planext4u_booking_runtime;

CREATE FUNCTION commerce.protect_saved_address_erasure_receipt()
RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
    RAISE EXCEPTION 'saved address erasure receipts are immutable';
END $$;
REVOKE ALL ON FUNCTION commerce.protect_saved_address_erasure_receipt() FROM PUBLIC;
CREATE TRIGGER saved_address_erasure_receipt_immutable BEFORE UPDATE OR DELETE ON commerce.saved_address_erasure_receipts
FOR EACH ROW EXECUTE FUNCTION commerce.protect_saved_address_erasure_receipt();
CREATE TRIGGER saved_address_erasure_receipt_no_truncate BEFORE TRUNCATE ON commerce.saved_address_erasure_receipts
FOR EACH STATEMENT EXECUTE FUNCTION commerce.protect_saved_address_erasure_receipt();

ALTER TABLE commerce.checkout_commands ADD COLUMN address_replay_retired_at timestamptz;
ALTER TABLE commerce.checkout_commands ADD CONSTRAINT checkout_address_replay_retired_shape
    CHECK (address_replay_retired_at IS NULL OR (
        request_fingerprint=repeat('0',64) AND isfinite(address_replay_retired_at) AND (
            command_type IN ('ADDRESS_CREATE','ADDRESS_UPDATE') AND response_payload='{}'::jsonb
            OR command_type='QUOTE' AND NOT response_payload ? 'address'
        )
    ));
ALTER TABLE commerce.checkout_quotes ADD COLUMN address_retired_at timestamptz;
ALTER TABLE commerce.checkout_quotes ADD CONSTRAINT checkout_quote_address_retired_shape
    CHECK (address_retired_at IS NULL OR (NOT snapshot ? 'address' AND isfinite(address_retired_at)));

CREATE FUNCTION commerce.saved_address_write_allowed(p_tenant uuid,p_country text,p_subject uuid)
RETURNS boolean LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF current_setting('transaction_isolation') <> 'read committed' OR p_tenant IS NULL OR p_country IS NULL OR p_subject IS NULL THEN RETURN false; END IF;
    IF NOT pg_try_advisory_xact_lock_shared(hashtextextended('saved-address:'||p_tenant::text||':'||p_country||':'||p_subject::text,0)) THEN
        RETURN false;
    END IF;
    RETURN NOT EXISTS (SELECT 1 FROM commerce.saved_address_erasure_receipts
        WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=p_subject);
END $$;
REVOKE ALL ON FUNCTION commerce.saved_address_write_allowed(uuid,text,uuid) FROM PUBLIC;
GRANT USAGE ON SCHEMA commerce TO planext4u_ordering_owner,planext4u_booking_owner;
GRANT EXECUTE ON FUNCTION commerce.saved_address_write_allowed(uuid,text,uuid)
TO planext4u_commerce_runtime,planext4u_ordering_owner,planext4u_booking_owner;

CREATE FUNCTION commerce.fence_saved_address_write()
RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
    IF TG_OP='UPDATE' AND (OLD.tenant_id,OLD.country,OLD.customer_identity_id) IS DISTINCT FROM
        (NEW.tenant_id,NEW.country,NEW.customer_identity_id) THEN RAISE EXCEPTION 'saved address source scope is immutable'; END IF;
    IF TG_TABLE_NAME='checkout_quotes' THEN
        IF TG_OP='UPDATE' AND OLD.address_retired_at IS NOT NULL THEN RAISE EXCEPTION 'retired checkout quote is immutable'; END IF;
        IF NEW.address_retired_at IS NOT NULL AND current_user <> 'planext4u_commerce_owner' THEN
            RAISE EXCEPTION 'redacting quote addresses requires the owner';
        END IF;
    END IF;
    IF NOT commerce.saved_address_write_allowed(NEW.tenant_id,NEW.country,NEW.customer_identity_id) THEN
        RAISE SQLSTATE 'P4E02' USING MESSAGE='saved address source cannot be written';
    END IF;
    RETURN NEW;
END $$;
REVOKE ALL ON FUNCTION commerce.fence_saved_address_write() FROM PUBLIC;
-- Alphabetical trigger order fences a waiting writer before its geography lock.
CREATE TRIGGER address_erasure_scope_fence BEFORE INSERT OR UPDATE ON commerce.customer_addresses
FOR EACH ROW EXECUTE FUNCTION commerce.fence_saved_address_write();
CREATE TRIGGER address_erasure_quote_fence BEFORE INSERT OR UPDATE ON commerce.checkout_quotes
FOR EACH ROW EXECUTE FUNCTION commerce.fence_saved_address_write();
CREATE TRIGGER address_erasure_checkout_intent_fence BEFORE INSERT ON commerce.checkout_place_intents
FOR EACH ROW EXECUTE FUNCTION commerce.fence_saved_address_write();

CREATE FUNCTION commerce.fence_checkout_address_replay()
RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
    IF TG_OP<>'INSERT' AND OLD.address_replay_retired_at IS NOT NULL THEN
        RAISE EXCEPTION 'retired address replay is immutable';
    END IF;
    IF TG_OP='DELETE' THEN RETURN OLD; END IF;
    IF TG_OP='UPDATE' AND (OLD.tenant_id,OLD.country,OLD.customer_identity_id,OLD.command_type,OLD.idempotency_key) IS DISTINCT FROM
        (NEW.tenant_id,NEW.country,NEW.customer_identity_id,NEW.command_type,NEW.idempotency_key) THEN
        RAISE EXCEPTION 'checkout replay scope is immutable';
    END IF;
    IF NEW.address_replay_retired_at IS NOT NULL AND current_user <> 'planext4u_commerce_owner' THEN
        RAISE EXCEPTION 'retiring address replays requires the owner';
    END IF;
    IF NEW.command_type IN ('ADDRESS_CREATE','ADDRESS_UPDATE','QUOTE','PLACE') AND
        NOT commerce.saved_address_write_allowed(NEW.tenant_id,NEW.country,NEW.customer_identity_id) THEN
        RAISE SQLSTATE 'P4E02' USING MESSAGE='saved address replay cannot be written';
    END IF;
    RETURN NEW;
END $$;
REVOKE ALL ON FUNCTION commerce.fence_checkout_address_replay() FROM PUBLIC;
CREATE TRIGGER address_erasure_replay_fence BEFORE INSERT OR UPDATE OR DELETE ON commerce.checkout_commands
FOR EACH ROW EXECUTE FUNCTION commerce.fence_checkout_address_replay();

-- Only a standard quote with the known pre-purchase schema has a separately
-- removable address. Governed geometry, routes and newer terms need review.
CREATE FUNCTION commerce.saved_address_quote_can_redact(p_snapshot jsonb,p_quote_id uuid,p_cutoff timestamptz)
RETURNS boolean LANGUAGE sql STABLE SET search_path=pg_catalog AS $$
    SELECT COALESCE(p_snapshot->>'id'=p_quote_id::text
        AND jsonb_typeof(p_snapshot->'address')='object'
        AND p_snapshot #>> '{address,id}' ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
        AND COALESCE(p_snapshot->>'fulfillment_mode','') IN ('','STANDARD')
        AND jsonb_typeof(p_snapshot->'total')='object'
        AND CASE WHEN p_snapshot->>'expires_at' ~ '(Z|[+-][0-9]{2}:[0-9]{2})$'
            AND pg_input_is_valid(p_snapshot->>'expires_at','timestamp with time zone')
            THEN (p_snapshot->>'expires_at')::timestamptz<=p_cutoff ELSE false END
        AND COALESCE(p_snapshot->'geography_decisions','[]'::jsonb)='[]'::jsonb
        AND p_snapshot-ARRAY['id','cart_revision','items','address','delivery','subtotal','discount','tax','fees',
            'product_tax','platform_fee','platform_fee_tax','delivery_fee','marketplace_commission','wallet_redemption_limit',
            'wallet_applied','wallet_points_redeemed','line_commercial_terms','total','promotion_code','pricing_policy_version',
            'commercial_policy_version','payment_methods','warnings','allowed_actions','expires_at','created_at',
            'fulfillment_mode','geography_decisions']='{}'::jsonb,false);
$$;
REVOKE ALL ON FUNCTION commerce.saved_address_quote_can_redact(jsonb,uuid,timestamptz) FROM PUBLIC;

CREATE FUNCTION commerce.execute_saved_address_erasure(p_tenant uuid,p_country text,p_subject text,p_change text,p_revision bigint,p_evidence uuid,p_catalog text)
RETURNS text LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    subject_id uuid;
    days integer;
    cutoff timestamptz;
    erased_time timestamptz;
    address_ids uuid[];
    replay_ids text[];
    quote_address_ids text[];
    references_to_check uuid[];
    replay_count integer;
    address_count integer;
    quote_count integer;
    quote_replay_count integer;
    removed integer;
    retired integer;
    quote_redacted integer;
    quote_replay_retired integer;
    blocked_replays boolean;
    blocked_quotes boolean;
    blocked_quote_replays boolean;
    prior commerce.saved_address_erasure_receipts%ROWTYPE;
BEGIN
    IF current_setting('transaction_isolation') <> 'read committed' OR p_tenant IS NULL OR p_country IS NULL OR p_country NOT IN ('IN','NG')
        OR p_subject IS NULL OR p_subject !~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
        OR p_change IS NULL OR p_change !~ '^change-[a-f0-9]{64}$' OR p_revision IS NULL OR p_revision<=0
        OR p_evidence IS NULL OR p_catalog IS NULL OR p_catalog !~ '^[a-f0-9]{64}$' THEN RETURN 'BLOCKED'; END IF;
    subject_id := p_subject::uuid;
    IF subject_id='00000000-0000-0000-0000-000000000000'::uuid THEN RETURN 'BLOCKED'; END IF;
    IF admin.scoped_account_erasure_approved(p_tenant,p_country,p_subject,p_change,p_revision,p_evidence,'ERASE_SAVED_ADDRESSES') IS DISTINCT FROM true THEN RETURN 'BLOCKED'; END IF;
    days := configuration.scoped_account_erasure_retention_days(p_tenant,p_country,p_subject,p_revision,p_evidence,p_catalog,'transaction.saved_addresses');
    IF days IS NULL OR days NOT BETWEEN 0 AND 36500 THEN RETURN 'BLOCKED'; END IF;
    -- Geography mutations and identity lifecycle share this lock. Take it
    -- exclusively before the identity reader acquires its shared lock.
    IF NOT pg_try_advisory_xact_lock(hashtextextended('commercialgeo:'||p_tenant::text,0))
        OR NOT pg_try_advisory_xact_lock(hashtextextended('saved-address:'||p_tenant::text||':'||p_country||':'||p_subject,0))
        OR identity.scoped_account_erasure_subject_effective(p_tenant,p_subject) IS DISTINCT FROM true THEN RETURN 'BLOCKED'; END IF;

    SELECT * INTO prior FROM commerce.saved_address_erasure_receipts
    WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=subject_id;
    IF FOUND THEN
        IF (prior.change_id,prior.policy_revision,prior.evidence_id,prior.catalog_fingerprint)
            IS NOT DISTINCT FROM (p_change,p_revision,p_evidence,p_catalog) THEN RETURN 'ERASED'; END IF;
        RETURN 'BLOCKED';
    END IF;

    erased_time := clock_timestamp();
    cutoff := erased_time - days * interval '24 hours';
    SELECT ARRAY(SELECT id FROM commerce.customer_addresses
        WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=subject_id LIMIT 501) INTO address_ids;
    address_count := cardinality(address_ids);
    SELECT count(*), array_agg(address_id), COALESCE(bool_or(
        address_id IS NULL OR address_id !~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
        OR created_at>cutoff OR NOT isfinite(created_at) OR address_replay_retired_at IS NOT NULL),false)
    INTO replay_count,replay_ids,blocked_replays
    FROM (SELECT response_payload->>'id' AS address_id,created_at,address_replay_retired_at
        FROM commerce.checkout_commands WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=subject_id
        AND command_type IN ('ADDRESS_CREATE','ADDRESS_UPDATE') LIMIT 501) AS replays;
    IF address_count>500 OR replay_count>500 OR blocked_replays
        OR EXISTS (SELECT 1 FROM commerce.customer_addresses WHERE id=ANY(address_ids) AND (updated_at>cutoff OR NOT isfinite(updated_at)))
        THEN RETURN 'BLOCKED'; END IF;

    SELECT count(*),array_agg(snapshot #>> '{address,id}'), COALESCE(bool_or(
        address_retired_at IS NOT NULL OR expires_at>cutoff OR NOT isfinite(expires_at)
        OR NOT commerce.saved_address_quote_can_redact(snapshot,id,cutoff)),false)
    INTO quote_count,quote_address_ids,blocked_quotes
    FROM (SELECT id,snapshot,address_retired_at,expires_at FROM commerce.checkout_quotes
        WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=subject_id LIMIT 501) AS quotes;
    IF quote_count>500 OR blocked_quotes OR address_count + replay_count + quote_count=0 THEN RETURN 'BLOCKED'; END IF;

    SELECT count(*), COALESCE(bool_or(created_at>cutoff OR NOT isfinite(created_at) OR address_replay_retired_at IS NOT NULL
        OR NOT EXISTS (SELECT 1 FROM commerce.checkout_quotes q
            WHERE q.tenant_id=p_tenant AND q.country=p_country AND q.customer_identity_id=subject_id
              AND q.id=CASE WHEN replay.response_payload->>'id' ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
                THEN (replay.response_payload->>'id')::uuid END
              AND q.snapshot=replay.response_payload AND q.request_fingerprint=replay.request_fingerprint)),false)
    INTO quote_replay_count,blocked_quote_replays
    FROM (SELECT response_payload,request_fingerprint,created_at,address_replay_retired_at FROM commerce.checkout_commands
        WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=subject_id AND command_type='QUOTE' LIMIT 501) AS replay;
    IF quote_replay_count>500 OR blocked_quote_replays THEN RETURN 'BLOCKED'; END IF;
    SELECT ARRAY(SELECT DISTINCT id FROM unnest(address_ids || COALESCE(replay_ids::uuid[],'{}'::uuid[])
        || COALESCE(quote_address_ids::uuid[],'{}'::uuid[])) AS ids(id)) INTO references_to_check;
    IF cardinality(references_to_check)>250 THEN RETURN 'BLOCKED'; END IF;

    -- Preserve pricing, purchase recovery, and delivery facts of any age.
    IF EXISTS (SELECT 1 FROM commerce.checkout_place_intents WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=subject_id)
        OR EXISTS (SELECT 1 FROM commerce.checkout_commands WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=subject_id AND command_type='PLACE')
        OR EXISTS (SELECT 1 FROM commerce.checkout_processes WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=subject_id AND process_type='CHECKOUT')
        OR ordering.saved_address_history_retained(p_tenant,p_country,subject_id) IS DISTINCT FROM false
        OR booking.saved_address_history_retained(p_tenant,p_country,subject_id,references_to_check) IS DISTINCT FROM false
        OR fulfillment.saved_address_routing_retained(p_tenant,p_country,subject_id,references_to_check) IS DISTINCT FROM false
        OR configuration.saved_address_geography_retained(p_tenant,p_country,subject_id,references_to_check) IS DISTINCT FROM false
        THEN RETURN 'BLOCKED'; END IF;

    DELETE FROM commerce.customer_addresses WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=subject_id;
    GET DIAGNOSTICS removed = ROW_COUNT;
    UPDATE commerce.checkout_commands SET response_payload='{}',request_fingerprint=repeat('0',64),address_replay_retired_at=erased_time
    WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=subject_id AND command_type IN ('ADDRESS_CREATE','ADDRESS_UPDATE');
    GET DIAGNOSTICS retired = ROW_COUNT;
    UPDATE commerce.checkout_quotes SET snapshot=snapshot-'address',address_retired_at=erased_time
    WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=subject_id;
    GET DIAGNOSTICS quote_redacted = ROW_COUNT;
    UPDATE commerce.checkout_commands SET response_payload=response_payload-'address',request_fingerprint=repeat('0',64),address_replay_retired_at=erased_time
    WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=subject_id AND command_type='QUOTE';
    GET DIAGNOSTICS quote_replay_retired = ROW_COUNT;
    IF removed<>address_count OR retired<>replay_count OR quote_redacted<>quote_count OR quote_replay_retired<>quote_replay_count
        THEN RAISE EXCEPTION 'saved address erasure inventory changed'; END IF;
    INSERT INTO commerce.saved_address_erasure_receipts(tenant_id,country,customer_identity_id,change_id,policy_revision,evidence_id,catalog_fingerprint,
        retention_days,addresses_removed,address_replays_retired,quote_addresses_redacted,quote_replays_retired,erased_at)
    VALUES(p_tenant,p_country,subject_id,p_change,p_revision,p_evidence,p_catalog,days,removed,retired,quote_redacted,quote_replay_retired,erased_time);
    RETURN 'ERASED';
END $$;
REVOKE ALL ON FUNCTION commerce.execute_saved_address_erasure(uuid,text,text,text,bigint,uuid,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION commerce.execute_saved_address_erasure(uuid,text,text,text,bigint,uuid,text) TO planext4u_admin_runtime;

CREATE FUNCTION commerce.saved_address_erasure_ready()
RETURNS boolean LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT COALESCE(has_function_privilege(current_user,to_regprocedure('admin.scoped_account_erasure_approved(uuid,text,text,text,bigint,uuid,text)'),'EXECUTE'),false)
       AND COALESCE(has_function_privilege(current_user,to_regprocedure('configuration.scoped_account_erasure_retention_days(uuid,text,text,bigint,uuid,text,text)'),'EXECUTE'),false)
       AND COALESCE(has_function_privilege(current_user,to_regprocedure('identity.scoped_account_erasure_subject_effective(uuid,text)'),'EXECUTE'),false)
       AND COALESCE(has_function_privilege(current_user,to_regprocedure('ordering.saved_address_history_retained(uuid,text,uuid)'),'EXECUTE'),false)
       AND COALESCE(has_function_privilege(current_user,to_regprocedure('booking.saved_address_history_retained(uuid,text,uuid,uuid[])'),'EXECUTE'),false)
       AND COALESCE(has_function_privilege(current_user,to_regprocedure('fulfillment.saved_address_routing_retained(uuid,text,uuid,uuid[])'),'EXECUTE'),false)
       AND COALESCE(has_function_privilege(current_user,to_regprocedure('configuration.saved_address_geography_retained(uuid,text,uuid,uuid[])'),'EXECUTE'),false);
$$;
REVOKE ALL ON FUNCTION commerce.saved_address_erasure_ready() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION commerce.saved_address_erasure_ready() TO planext4u_admin_runtime;
RESET ROLE;
