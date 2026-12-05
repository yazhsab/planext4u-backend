SET ROLE planext4u_ordering_owner;
SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));

CREATE FUNCTION ordering.reject_tombstoned_delivery_photo_references()
RETURNS trigger LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE refs uuid[];
DECLARE ref uuid;
BEGIN
    IF TG_TABLE_NAME='delivery_proofs' THEN
        refs:=ARRAY[NEW.photo_asset_id];
    ELSIF TG_TABLE_NAME='idempotency_records' THEN
        refs:=ordering.private_delivery_photo_locators(NEW.response_payload);
    ELSE
        refs:=ordering.private_delivery_photo_locators(NEW.state_snapshot);
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
        WHERE n.nspname='media' AND c.relname='unused_delivery_photo_tombstone_guard_installed') THEN RETURN NEW; END IF;
    FOR ref IN SELECT DISTINCT id FROM unnest(refs) AS item(id)
        WHERE id IS NOT NULL AND id<>'00000000-0000-0000-0000-000000000000'::uuid ORDER BY id LOOP
        IF media.untombstoned_delivery_photo_reference(ref) IS NOT TRUE THEN
            RAISE check_violation USING MESSAGE='delivery photo reference is unavailable';
        END IF;
    END LOOP;
    RETURN NEW;
EXCEPTION WHEN undefined_function OR undefined_table OR invalid_schema_name OR insufficient_privilege THEN
    RAISE check_violation USING MESSAGE='delivery photo reference authority is unavailable';
END $$;
REVOKE ALL ON FUNCTION ordering.reject_tombstoned_delivery_photo_references() FROM PUBLIC;

DO $$ DECLARE relation regclass;
BEGIN
    FOREACH relation IN ARRAY ARRAY['ordering.orders'::regclass,
        'ordering.shipments'::regclass,
        'ordering.delivery_proofs'::regclass,
        'ordering.idempotency_records'::regclass] LOOP
        EXECUTE format('CREATE TRIGGER reject_tombstoned_delivery_photo_references AFTER INSERT OR UPDATE ON %s
            FOR EACH ROW EXECUTE FUNCTION ordering.reject_tombstoned_delivery_photo_references()',relation);
        EXECUTE format('ALTER TABLE %s ENABLE ALWAYS TRIGGER reject_tombstoned_delivery_photo_references',relation);
    END LOOP;
END $$;

CREATE FUNCTION ordering.lock_unused_delivery_photo_retained_at(
    p_tenant uuid,p_country text,p_customer uuid,p_order uuid,p_used uuid,p_asset uuid
) RETURNS timestamptz LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF (SELECT count(*) FROM pg_trigger t WHERE t.tgfoid='ordering.reject_tombstoned_delivery_photo_references()'::regprocedure
          AND t.tgenabled='A' AND NOT t.tgisinternal AND t.tgname='reject_tombstoned_delivery_photo_references'
          AND t.tgrelid IN ('ordering.orders'::regclass,
        'ordering.shipments'::regclass,
        'ordering.delivery_proofs'::regclass,
        'ordering.idempotency_records'::regclass))<>4 THEN RETURN NULL; END IF;
    IF ordering.lock_unused_delivery_photo_source(p_tenant,p_country,p_customer,p_order,p_used,p_asset) IS NOT TRUE THEN RETURN NULL; END IF;
    RETURN (SELECT o.updated_at FROM ordering.orders o WHERE o.id=p_order AND o.tenant_id=p_tenant
        AND o.country=p_country AND o.customer_identity_id=p_customer);
END $$;
REVOKE ALL ON FUNCTION ordering.lock_unused_delivery_photo_retained_at(uuid,text,uuid,uuid,uuid,uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION ordering.lock_unused_delivery_photo_retained_at(uuid,text,uuid,uuid,uuid,uuid) TO planext4u_media_owner;
CREATE FUNCTION ordering.unused_delivery_photo_fences_ready()
RETURNS boolean LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT (SELECT count(*) FROM pg_trigger t WHERE t.tgenabled='A' AND NOT t.tgisinternal
        AND t.tgrelid IN ('ordering.orders'::regclass,'ordering.shipments'::regclass,
            'ordering.delivery_proofs'::regclass,'ordering.idempotency_records'::regclass)
        AND ((t.tgfoid='ordering.protect_private_delivery_photo_references()'::regprocedure
            AND t.tgname IN ('private_delivery_photo_write_fence','private_delivery_photo_no_truncate'))
          OR (t.tgfoid='ordering.reject_tombstoned_delivery_photo_references()'::regprocedure
            AND t.tgname='reject_tombstoned_delivery_photo_references')))=12;
$$;
REVOKE ALL ON FUNCTION ordering.unused_delivery_photo_fences_ready() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION ordering.unused_delivery_photo_fences_ready() TO planext4u_media_owner;

RESET ROLE;
