SET ROLE planext4u_ordering_owner;
SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));

CREATE FUNCTION ordering.private_delivery_photo_uuid(p_value jsonb)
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

-- Both Order and Shipment carry Proof. Full Order responses also copy
-- sibling shipment history; keep all exact locators, even after scope drift.
-- The nil UUID is a corruption marker, never a usable photo locator.
CREATE FUNCTION ordering.private_delivery_photo_locators(p_payload jsonb)
RETURNS uuid[] LANGUAGE sql IMMUTABLE SET search_path=pg_catalog AS $$
    SELECT ARRAY(
        SELECT coalesce(ordering.private_delivery_photo_uuid(locator),'00000000-0000-0000-0000-000000000000')
        FROM jsonb_path_query(p_payload,'lax $.**.photo_asset_id') AS value(locator)
        UNION
        SELECT ordering.private_delivery_photo_uuid(nested)
        FROM jsonb_path_query(p_payload,'lax $.**.photo_asset_id') AS value(locator)
        CROSS JOIN LATERAL jsonb_path_query(locator,'strict $.** ? (@.type() == "string")') AS parts(nested)
        WHERE jsonb_typeof(locator) IN ('object','array') AND ordering.private_delivery_photo_uuid(nested) IS NOT NULL
        ORDER BY 1);
$$;

CREATE INDEX unused_delivery_photo_typed_refs ON ordering.delivery_proofs(photo_asset_id)
    WHERE photo_asset_id IS NOT NULL;
CREATE INDEX unused_delivery_photo_order_refs ON ordering.orders
    USING gin (ordering.private_delivery_photo_locators(state_snapshot));
CREATE INDEX unused_delivery_photo_shipment_refs ON ordering.shipments
    USING gin (ordering.private_delivery_photo_locators(state_snapshot));
CREATE INDEX unused_delivery_photo_replay_refs ON ordering.idempotency_records
    USING gin (ordering.private_delivery_photo_locators(response_payload));
CREATE INDEX unused_delivery_photo_replay_order ON ordering.idempotency_records
    (ordering.private_delivery_photo_uuid(response_payload->'id'));

CREATE FUNCTION ordering.protect_private_delivery_photo_references()
RETURNS trigger LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    before_refs uuid[];
    after_refs uuid[];
    before_order uuid;
    after_order uuid;
    before_scope text;
    after_scope text;
    key text;
BEGIN
    IF TG_OP='TRUNCATE' THEN
        RAISE check_violation USING MESSAGE='retained Product delivery evidence cannot be truncated';
    END IF;
    IF TG_TABLE_NAME='delivery_proofs' THEN
        IF TG_OP<>'INSERT' THEN before_refs:=ARRAY[OLD.photo_asset_id]; before_order:=OLD.order_id; END IF;
        IF TG_OP<>'DELETE' THEN after_refs:=ARRAY[NEW.photo_asset_id]; after_order:=NEW.order_id; END IF;
    ELSIF TG_TABLE_NAME='idempotency_records' THEN
        IF TG_OP<>'INSERT' THEN
            before_refs:=ordering.private_delivery_photo_locators(OLD.response_payload);
            before_order:=ordering.private_delivery_photo_uuid(OLD.response_payload->'id');
            before_scope:=OLD.tenant_id::text||':'||OLD.country||':'||OLD.customer_identity_id::text;
        END IF;
        IF TG_OP<>'DELETE' THEN
            after_refs:=ordering.private_delivery_photo_locators(NEW.response_payload);
            after_order:=ordering.private_delivery_photo_uuid(NEW.response_payload->'id');
            after_scope:=NEW.tenant_id::text||':'||NEW.country||':'||NEW.customer_identity_id::text;
        END IF;
    ELSE
        IF TG_OP<>'INSERT' THEN
            before_refs:=ordering.private_delivery_photo_locators(OLD.state_snapshot);
            IF TG_TABLE_NAME='orders' THEN before_order:=OLD.id; ELSE before_order:=OLD.order_id; END IF;
        END IF;
        IF TG_OP<>'DELETE' THEN
            after_refs:=ordering.private_delivery_photo_locators(NEW.state_snapshot);
            IF TG_TABLE_NAME='orders' THEN after_order:=NEW.id; ELSE after_order:=NEW.order_id; END IF;
        END IF;
    END IF;

    -- Match the reader's customer/order/asset order, including OLD and NEW
    -- associations. NOWAIT prevents inversion with runtime-held row locks.
    FOR key IN SELECT DISTINCT value FROM unnest(ARRAY[before_scope,after_scope]) item(value)
        WHERE value IS NOT NULL ORDER BY value LOOP
        IF NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-private-delivery-photo-order-customer:'||key,0)) THEN
            RAISE serialization_failure USING MESSAGE='Product delivery replay scope is busy';
        END IF;
    END LOOP;
    FOR key IN SELECT DISTINCT value::text FROM unnest(ARRAY[before_order,after_order]) item(value)
        WHERE value IS NOT NULL ORDER BY value::text LOOP
        IF NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-private-delivery-photo-order:'||key,0)) THEN
            RAISE serialization_failure USING MESSAGE='Product delivery order is busy';
        END IF;
    END LOOP;
    FOR key IN SELECT DISTINCT value::text FROM unnest(coalesce(before_refs,'{}')||coalesce(after_refs,'{}')) item(value)
        WHERE value IS NOT NULL AND value<>'00000000-0000-0000-0000-000000000000'::uuid ORDER BY value::text LOOP
        IF NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature:'||key,0)) THEN
            RAISE serialization_failure USING MESSAGE='Product delivery photo reference is busy';
        END IF;
    END LOOP;
    IF TG_OP='DELETE' THEN RETURN OLD; END IF;
    RETURN NEW;
END $$;

DO $$ DECLARE relation regclass;
BEGIN
    FOREACH relation IN ARRAY ARRAY['ordering.delivery_proofs'::regclass,'ordering.orders'::regclass,
        'ordering.shipments'::regclass,'ordering.idempotency_records'::regclass] LOOP
        EXECUTE format('CREATE TRIGGER private_delivery_photo_write_fence BEFORE INSERT OR UPDATE OR DELETE ON %s
            FOR EACH ROW EXECUTE FUNCTION ordering.protect_private_delivery_photo_references()',relation);
        EXECUTE format('CREATE TRIGGER private_delivery_photo_no_truncate BEFORE TRUNCATE ON %s
            FOR EACH STATEMENT EXECUTE FUNCTION ordering.protect_private_delivery_photo_references()',relation);
        EXECUTE format('ALTER TABLE %s ENABLE ALWAYS TRIGGER private_delivery_photo_write_fence',relation);
        EXECUTE format('ALTER TABLE %s ENABLE ALWAYS TRIGGER private_delivery_photo_no_truncate',relation);
    END LOOP;
END $$;

CREATE FUNCTION ordering.lock_unused_delivery_photo_source(
    p_tenant uuid,p_country text,p_customer uuid,p_order uuid,p_used_photo uuid,p_candidate uuid
) RETURNS boolean LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    malformed constant uuid[]:=ARRAY['00000000-0000-0000-0000-000000000000'::uuid];
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
        OR (p_country='IN' AND p_used_photo<>p_candidate AND malformed[1] <>
            ALL(ARRAY[p_tenant,p_customer,p_order,p_used_photo,p_candidate])) IS NOT TRUE
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature-schema',0))
        OR (SELECT count(*) FROM pg_trigger t
            WHERE t.tgfoid='ordering.protect_private_delivery_photo_references()'::regprocedure
                AND t.tgenabled='A' AND NOT t.tgisinternal
                AND t.tgname IN ('private_delivery_photo_write_fence','private_delivery_photo_no_truncate')
                AND t.tgrelid IN ('ordering.delivery_proofs'::regclass,'ordering.orders'::regclass,
                    'ordering.shipments'::regclass,'ordering.idempotency_records'::regclass))<>8
        OR NOT pg_try_advisory_xact_lock(hashtextextended(
            'media-private-delivery-photo-order-customer:'||p_tenant::text||':'||p_country||':'||p_customer::text,0))
        OR NOT pg_try_advisory_xact_lock(hashtextextended('media-private-delivery-photo-order:'||p_order::text,0))
        OR NOT pg_try_advisory_xact_lock(hashtextextended('media-private-delivery-signature:'||p_candidate::text,0)) THEN
        RETURN false;
    END IF;

    RETURN EXISTS (
        SELECT 1 FROM ordering.orders o JOIN ordering.delivery_proofs p ON p.order_id=o.id
        WHERE o.id=p_order AND o.tenant_id=p_tenant AND o.country=p_country AND o.customer_identity_id=p_customer
            AND o.status='COMPLETED' AND o.state_snapshot->>'id'=o.id::text
            AND o.state_snapshot->>'status'=o.status AND o.state_snapshot->'revision'=to_jsonb(o.revision)
            AND o.state_snapshot->'snapshot'=o.checkout_snapshot
            AND o.checkout_snapshot->>'fulfillment_mode'='STANDARD' AND NOT o.checkout_snapshot?'qcommerce_route'
            AND isfinite(o.created_at) AND isfinite(o.updated_at)
            AND o.created_at<=o.updated_at AND o.updated_at<=statement_timestamp()
            AND p.policy_version='fulfillment-private-pod-v1' AND p.photo_asset_id=p_used_photo
            AND o.state_snapshot #>> '{proof,policy_version}'=p.policy_version
            AND o.state_snapshot #>> '{proof,photo_asset_id}'=p_used_photo::text
            AND ordering.private_delivery_photo_locators(o.state_snapshot)=ARRAY[p_used_photo]
            AND NOT o.state_snapshot?'shipments'
    ) AND NOT EXISTS (SELECT 1 FROM ordering.shipments s WHERE s.order_id=p_order)
      AND NOT EXISTS (SELECT 1 FROM ordering.delivery_proofs p WHERE p.photo_asset_id=p_candidate)
      AND NOT EXISTS (SELECT 1 FROM ordering.orders o
        WHERE ordering.private_delivery_photo_locators(o.state_snapshot) @> ARRAY[p_candidate])
      AND NOT EXISTS (SELECT 1 FROM ordering.shipments s
        WHERE ordering.private_delivery_photo_locators(s.state_snapshot) @> ARRAY[p_candidate])
      AND NOT EXISTS (SELECT 1 FROM ordering.idempotency_records r
        WHERE ordering.private_delivery_photo_locators(r.response_payload) @> ARRAY[p_candidate])
      AND NOT EXISTS (
        SELECT 1 FROM ordering.idempotency_records r
        WHERE (
            r.tenant_id=p_tenant AND r.country=p_country AND r.customer_identity_id=p_customer
            AND (ordering.private_delivery_photo_uuid(r.response_payload->'id') IS NULL
                OR ordering.private_delivery_photo_locators(r.response_payload) @> malformed)
          ) OR (
            ordering.private_delivery_photo_uuid(r.response_payload->'id')=p_order
            AND (r.tenant_id IS DISTINCT FROM p_tenant OR r.country IS DISTINCT FROM p_country
                OR r.customer_identity_id IS DISTINCT FROM p_customer
                OR (r.response_payload?'proof' AND jsonb_typeof(r.response_payload->'proof') IS DISTINCT FROM 'object')
                OR r.response_payload?'shipments')
          )
      );
END $$;

REVOKE ALL ON FUNCTION ordering.private_delivery_photo_uuid(jsonb),ordering.private_delivery_photo_locators(jsonb),
    ordering.protect_private_delivery_photo_references(),
    ordering.lock_unused_delivery_photo_source(uuid,text,uuid,uuid,uuid,uuid) FROM PUBLIC;
-- Expression indexes evaluate as the existing table writer.
GRANT EXECUTE ON FUNCTION ordering.private_delivery_photo_uuid(jsonb),ordering.private_delivery_photo_locators(jsonb)
    TO planext4u_ordering_runtime;
GRANT USAGE ON SCHEMA ordering TO planext4u_media_owner;
GRANT EXECUTE ON FUNCTION ordering.lock_unused_delivery_photo_source(uuid,text,uuid,uuid,uuid,uuid)
    TO planext4u_media_owner;
COMMENT ON FUNCTION ordering.lock_unused_delivery_photo_source(uuid,text,uuid,uuid,uuid,uuid)
    IS 'Provisional owner-only Product delivery photo absence with held transaction locks; no authority to erase or persist tombstones.';

RESET ROLE;
