SET ROLE planext4u_booking_owner;
SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));

-- Service evidence has a separate Media purpose. Historical or restored
-- mismatches still count as references to the same globally unique asset.
CREATE FUNCTION booking.private_completion_photo_uuid(p_value jsonb)
RETURNS uuid LANGUAGE sql IMMUTABLE STRICT SET search_path=pg_catalog AS $$
    WITH raw AS (
        SELECT lower(regexp_replace(p_value #>> '{}','^[[:space:]]+|[[:space:]]+$','','g')) AS value
        WHERE jsonb_typeof(p_value)='string'
    ), normalized AS (
        SELECT CASE WHEN value ~ '^urn:uuid:' THEN substr(value,10) ELSE value END AS value FROM raw
    )
    SELECT CASE WHEN pg_input_is_valid(value,'uuid')
           THEN NULLIF(value::uuid,'00000000-0000-0000-0000-000000000000'::uuid) END
    FROM normalized;
$$;

CREATE FUNCTION booking.private_completion_photo_locators(p_payload jsonb)
RETURNS uuid[] LANGUAGE sql IMMUTABLE SET search_path=pg_catalog AS $$
    WITH fields AS (
        SELECT locator FROM jsonb_path_query(p_payload,'lax $.**.photo_asset_id') AS value(locator)
    )
    SELECT ARRAY(
        SELECT coalesce(booking.private_completion_photo_uuid(locator),'00000000-0000-0000-0000-000000000000')
        FROM fields
        UNION
        SELECT booking.private_completion_photo_uuid(nested)
        FROM fields CROSS JOIN LATERAL jsonb_path_query(locator,'strict $.** ? (@.type() == "string")') AS parts(nested)
        WHERE jsonb_typeof(locator) IN ('object','array') AND booking.private_completion_photo_uuid(nested) IS NOT NULL
        ORDER BY 1);
$$;

CREATE INDEX terminal_photo_completion_evidence_refs ON booking.completion_evidence(photo_asset_id);
CREATE INDEX terminal_photo_completion_replay_refs ON booking.idempotency_records
    USING gin (booking.private_completion_photo_locators(response_payload));

CREATE FUNCTION booking.protect_private_completion_photo_references()
RETURNS trigger LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    malformed constant uuid:='00000000-0000-0000-0000-000000000000';
    before_refs uuid[];
    after_refs uuid[];
    ref uuid;
    refs uuid[];
BEGIN
    IF TG_OP='TRUNCATE' THEN
        RAISE check_violation USING MESSAGE='retained service completion evidence cannot be truncated';
    END IF;
    IF TG_TABLE_NAME='completion_evidence' THEN
        IF TG_OP<>'INSERT' THEN before_refs:=ARRAY[OLD.photo_asset_id]; END IF;
        IF TG_OP<>'DELETE' THEN after_refs:=ARRAY[NEW.photo_asset_id]; END IF;
    ELSE
        IF TG_OP<>'INSERT' THEN before_refs:=booking.private_completion_photo_locators(OLD.response_payload); END IF;
        IF TG_OP<>'DELETE' THEN after_refs:=booking.private_completion_photo_locators(NEW.response_payload); END IF;
    END IF;
    refs:=coalesce(before_refs,'{}')||coalesce(after_refs,'{}');
    IF malformed=ANY(refs) AND NOT pg_try_advisory_xact_lock(
        hashtextextended('media-terminal-delivery-photo-ambiguous:booking',0)) THEN
        RAISE serialization_failure USING MESSAGE='ambiguous service completion photo history is busy';
    END IF;
    FOR ref IN SELECT DISTINCT id FROM unnest(refs) AS item(id)
        WHERE id<>malformed ORDER BY id LOOP
        IF NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature:'||ref::text,0)) THEN
            RAISE serialization_failure USING MESSAGE='service completion photo reference is busy';
        END IF;
    END LOOP;
    IF TG_OP='DELETE' THEN RETURN OLD; END IF;
    RETURN NEW;
END $$;

DO $$ DECLARE relation regclass;
BEGIN
    FOREACH relation IN ARRAY ARRAY['booking.completion_evidence'::regclass,'booking.idempotency_records'::regclass] LOOP
        EXECUTE format('CREATE TRIGGER terminal_delivery_photo_reference_fence BEFORE INSERT OR UPDATE OR DELETE ON %s
            FOR EACH ROW EXECUTE FUNCTION booking.protect_private_completion_photo_references()',relation);
        EXECUTE format('CREATE TRIGGER terminal_delivery_photo_no_truncate BEFORE TRUNCATE ON %s
            FOR EACH STATEMENT EXECUTE FUNCTION booking.protect_private_completion_photo_references()',relation);
        EXECUTE format('ALTER TABLE %s ENABLE ALWAYS TRIGGER terminal_delivery_photo_reference_fence',relation);
        EXECUTE format('ALTER TABLE %s ENABLE ALWAYS TRIGGER terminal_delivery_photo_no_truncate',relation);
    END LOOP;
END $$;

CREATE FUNCTION booking.terminal_delivery_photo_unreferenced(p_asset uuid)
RETURNS boolean LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    malformed constant uuid:='00000000-0000-0000-0000-000000000000';
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
        OR (p_asset<>malformed) IS NOT TRUE
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature-schema',0))
        OR (SELECT count(*) FROM pg_trigger t WHERE t.tgenabled='A' AND NOT t.tgisinternal
            AND t.tgfoid='booking.protect_private_completion_photo_references()'::regprocedure
            AND t.tgname IN ('terminal_delivery_photo_reference_fence','terminal_delivery_photo_no_truncate')
            AND t.tgrelid IN ('booking.completion_evidence'::regclass,'booking.idempotency_records'::regclass))<>4
        OR NOT pg_try_advisory_xact_lock(hashtextextended('media-private-delivery-signature:'||p_asset::text,0))
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-terminal-delivery-photo-ambiguous:booking',0)) THEN
        RETURN false;
    END IF;

    RETURN NOT EXISTS (
        SELECT 1 FROM booking.completion_evidence WHERE photo_asset_id IN (p_asset,malformed)
    ) AND NOT EXISTS (
        SELECT 1 FROM booking.idempotency_records
        WHERE booking.private_completion_photo_locators(response_payload) @> ARRAY[p_asset]
           OR booking.private_completion_photo_locators(response_payload) @> ARRAY[malformed]
    );
END $$;

REVOKE ALL ON FUNCTION booking.private_completion_photo_uuid(jsonb),booking.private_completion_photo_locators(jsonb),
    booking.protect_private_completion_photo_references(),booking.terminal_delivery_photo_unreferenced(uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION booking.private_completion_photo_uuid(jsonb),booking.private_completion_photo_locators(jsonb)
    TO planext4u_booking_runtime;
GRANT USAGE ON SCHEMA booking TO planext4u_media_owner;
GRANT EXECUTE ON FUNCTION booking.terminal_delivery_photo_unreferenced(uuid) TO planext4u_media_owner;
RESET ROLE;
