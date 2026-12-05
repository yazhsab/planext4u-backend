SET ROLE planext4u_commerce_owner;
SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));

CREATE FUNCTION commerce.private_delivery_photo_replay_uuid(p_value jsonb)
RETURNS uuid LANGUAGE sql IMMUTABLE STRICT SET search_path=pg_catalog AS $$
    WITH raw AS (
        SELECT lower(regexp_replace(p_value #>> '{}','^[[:space:]]+|[[:space:]]+$','','g')) AS value
        WHERE jsonb_typeof(p_value)='string'
    ), normalized AS (
        SELECT CASE WHEN value ~ '^urn:uuid:' THEN substr(value,10)
                    WHEN value ~ '^\{[a-f0-9-]{36}\}$' THEN substr(value,2,36)
                    ELSE value END AS value FROM raw
    )
    SELECT CASE WHEN value ~ '^([a-f0-9]{32}|[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12})$'
        THEN NULLIF(value::uuid,'00000000-0000-0000-0000-000000000000'::uuid) END
    FROM normalized;
$$;

-- PLACE embeds a full Order, including aggregate and sibling shipment
-- Proof snapshots. Also find exact UUIDs in malformed/restored copies even
-- when the containing command type, customer or order association drifted.
-- The nil UUID marks malformed data, never a usable locator.
CREATE FUNCTION commerce.private_delivery_photo_replay_locators(p_payload jsonb)
RETURNS uuid[] LANGUAGE sql IMMUTABLE SET search_path=pg_catalog AS $$
    WITH fields AS (
        SELECT locator FROM jsonb_path_query(p_payload,'lax $.**.photo_asset_id') AS value(locator)
    )
    SELECT ARRAY(
        SELECT coalesce(commerce.private_delivery_photo_replay_uuid(locator),'00000000-0000-0000-0000-000000000000')
        FROM fields
        UNION
        SELECT commerce.private_delivery_photo_replay_uuid(nested)
        FROM fields CROSS JOIN LATERAL jsonb_path_query(locator,'strict $.** ? (@.type() == "string")') AS parts(nested)
        WHERE jsonb_typeof(locator) IN ('object','array') AND commerce.private_delivery_photo_replay_uuid(nested) IS NOT NULL
        ORDER BY 1);
$$;

CREATE INDEX private_delivery_photo_checkout_replay_refs ON commerce.checkout_commands
    USING gin (commerce.private_delivery_photo_replay_locators(response_payload));
CREATE INDEX private_delivery_photo_checkout_replay_order ON commerce.checkout_commands
    (commerce.private_delivery_photo_replay_uuid(response_payload #> '{order,id}'));

CREATE FUNCTION commerce.protect_private_delivery_photo_checkout_replays()
RETURNS trigger LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    before_refs uuid[];
    after_refs uuid[];
    before_order uuid;
    after_order uuid;
    before_scope text;
    after_scope text;
    key text;
    invalid_uuid constant uuid:='00000000-0000-0000-0000-000000000000';
BEGIN
    IF TG_OP='TRUNCATE' THEN
        RAISE check_violation USING MESSAGE='checkout replay evidence cannot be truncated';
    END IF;
    IF TG_OP<>'INSERT' THEN
        before_refs:=commerce.private_delivery_photo_replay_locators(OLD.response_payload);
        before_order:=commerce.private_delivery_photo_replay_uuid(OLD.response_payload #> '{order,id}');
        IF OLD.command_type='PLACE' OR OLD.response_payload?'order' OR invalid_uuid=ANY(before_refs) THEN
            before_scope:=OLD.tenant_id::text||':'||OLD.country||':'||OLD.customer_identity_id::text;
        END IF;
    END IF;
    IF TG_OP<>'DELETE' THEN
        after_refs:=commerce.private_delivery_photo_replay_locators(NEW.response_payload);
        after_order:=commerce.private_delivery_photo_replay_uuid(NEW.response_payload #> '{order,id}');
        IF NEW.command_type='PLACE' OR NEW.response_payload?'order' OR invalid_uuid=ANY(after_refs) THEN
            after_scope:=NEW.tenant_id::text||':'||NEW.country||':'||NEW.customer_identity_id::text;
        END IF;
    END IF;

    -- Runtime may already hold the replay row and saved-address locks.
    -- Try both old and new keys in the reader's order without waiting.
    FOR key IN SELECT DISTINCT value FROM unnest(ARRAY[before_scope,after_scope]) item(value)
        WHERE value IS NOT NULL ORDER BY value LOOP
        IF NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-private-delivery-photo-checkout-customer:'||key,0)) THEN
            RAISE serialization_failure USING MESSAGE='checkout replay scope is busy';
        END IF;
    END LOOP;
    FOR key IN SELECT DISTINCT value::text FROM unnest(ARRAY[before_order,after_order]) item(value)
        WHERE value IS NOT NULL ORDER BY value::text LOOP
        IF NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-private-delivery-photo-checkout-order:'||key,0)) THEN
            RAISE serialization_failure USING MESSAGE='checkout replay order is busy';
        END IF;
    END LOOP;
    FOR key IN SELECT DISTINCT value::text FROM unnest(coalesce(before_refs,'{}')||coalesce(after_refs,'{}')) item(value)
        WHERE value IS NOT NULL AND value<>'00000000-0000-0000-0000-000000000000'::uuid ORDER BY value::text LOOP
        IF NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature:'||key,0)) THEN
            RAISE serialization_failure USING MESSAGE='checkout replay photo reference is busy';
        END IF;
    END LOOP;
    IF TG_OP='DELETE' THEN RETURN OLD; END IF;
    RETURN NEW;
END $$;

CREATE TRIGGER private_delivery_photo_checkout_replay_fence BEFORE INSERT OR UPDATE OR DELETE ON commerce.checkout_commands
    FOR EACH ROW EXECUTE FUNCTION commerce.protect_private_delivery_photo_checkout_replays();
CREATE TRIGGER private_delivery_photo_checkout_replay_no_truncate BEFORE TRUNCATE ON commerce.checkout_commands
    FOR EACH STATEMENT EXECUTE FUNCTION commerce.protect_private_delivery_photo_checkout_replays();
ALTER TABLE commerce.checkout_commands ENABLE ALWAYS TRIGGER private_delivery_photo_checkout_replay_fence;
ALTER TABLE commerce.checkout_commands ENABLE ALWAYS TRIGGER private_delivery_photo_checkout_replay_no_truncate;

CREATE FUNCTION commerce.lock_unused_delivery_photo_replay(
    p_tenant uuid,p_country text,p_customer uuid,p_order uuid,p_candidate uuid
) RETURNS boolean LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    invalid_uuid constant uuid:='00000000-0000-0000-0000-000000000000';
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
        OR (p_country='IN' AND invalid_uuid<>ALL(ARRAY[p_tenant,p_customer,p_order,p_candidate])) IS NOT TRUE
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature-schema',0))
        OR (SELECT count(*) FROM pg_trigger t
            WHERE t.tgrelid='commerce.checkout_commands'::regclass
                AND t.tgfoid='commerce.protect_private_delivery_photo_checkout_replays()'::regprocedure
                AND t.tgenabled='A' AND NOT t.tgisinternal AND t.tgname IN
                    ('private_delivery_photo_checkout_replay_fence','private_delivery_photo_checkout_replay_no_truncate'))<>2
        OR NOT pg_try_advisory_xact_lock(hashtextextended(
            'media-private-delivery-photo-checkout-customer:'||p_tenant::text||':'||p_country||':'||p_customer::text,0))
        OR NOT pg_try_advisory_xact_lock(hashtextextended('media-private-delivery-photo-checkout-order:'||p_order::text,0))
        OR NOT pg_try_advisory_xact_lock(hashtextextended('media-private-delivery-signature:'||p_candidate::text,0)) THEN
        RETURN false;
    END IF;

    -- Require one exact known-scope PLACE response. Missing, malformed or
    -- reassociated history cannot be used to corroborate the other owners.
    RETURN (SELECT count(*) FROM (
        SELECT 1 FROM commerce.checkout_commands c
        WHERE commerce.private_delivery_photo_replay_uuid(c.response_payload #> '{order,id}')=p_order
        LIMIT 2
    ) copies)=1 AND EXISTS (
        SELECT 1 FROM commerce.checkout_commands c
        WHERE c.tenant_id=p_tenant AND c.country=p_country AND c.customer_identity_id=p_customer
            AND c.command_type='PLACE' AND c.address_replay_retired_at IS NULL
            AND commerce.private_delivery_photo_replay_uuid(c.response_payload #> '{order,id}')=p_order
            AND jsonb_typeof(c.response_payload->'order')='object'
            AND jsonb_typeof(c.response_payload #> '{order,snapshot}')='object'
            AND commerce.private_delivery_photo_replay_uuid(c.response_payload #> '{quote,id}') IS NOT NULL
            AND commerce.private_delivery_photo_replay_uuid(c.response_payload #> '{payment,id}')=
                commerce.private_delivery_photo_replay_uuid(c.response_payload #> '{order,snapshot,payment_id}')
            AND commerce.private_delivery_photo_replay_uuid(c.response_payload #> '{reservation,id}')=
                commerce.private_delivery_photo_replay_uuid(c.response_payload #> '{order,snapshot,reservation_id}')
            AND c.response_payload #>> '{reservation,tenant_id}'=p_tenant::text
            AND c.response_payload #>> '{reservation,country}'=p_country
            AND NOT (c.response_payload->'order')?'shipments'
            AND (NOT (c.response_payload->'order')?'proof' OR jsonb_typeof(c.response_payload #> '{order,proof}')='object')
            AND c.request_fingerprint ~ '^[a-f0-9]{64}$' AND c.request_fingerprint<>repeat('0',64)
            AND isfinite(c.created_at) AND c.created_at<=statement_timestamp()
    ) AND NOT EXISTS (
        SELECT 1 FROM commerce.checkout_commands c
        WHERE commerce.private_delivery_photo_replay_locators(c.response_payload) @> ARRAY[p_candidate]
    ) AND NOT EXISTS (
        SELECT 1 FROM commerce.checkout_commands c
        WHERE c.tenant_id=p_tenant AND c.country=p_country AND c.customer_identity_id=p_customer
            AND (((c.command_type='PLACE' OR c.response_payload?'order')
                    AND commerce.private_delivery_photo_replay_uuid(c.response_payload #> '{order,id}') IS NULL)
                OR commerce.private_delivery_photo_replay_locators(c.response_payload) @> ARRAY[invalid_uuid])
    );
END $$;

REVOKE ALL ON FUNCTION commerce.private_delivery_photo_replay_uuid(jsonb),commerce.private_delivery_photo_replay_locators(jsonb),
    commerce.protect_private_delivery_photo_checkout_replays(),
    commerce.lock_unused_delivery_photo_replay(uuid,text,uuid,uuid,uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION commerce.private_delivery_photo_replay_uuid(jsonb),commerce.private_delivery_photo_replay_locators(jsonb)
    TO planext4u_commerce_runtime;
GRANT USAGE ON SCHEMA commerce TO planext4u_media_owner;
GRANT EXECUTE ON FUNCTION commerce.lock_unused_delivery_photo_replay(uuid,text,uuid,uuid,uuid) TO planext4u_media_owner;
COMMENT ON FUNCTION commerce.lock_unused_delivery_photo_replay(uuid,text,uuid,uuid,uuid)
    IS 'Owner-only checkout replay evidence with transaction-lifetime locks. This does not authorize Media erasure.';

RESET ROLE;
