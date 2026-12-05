SET ROLE planext4u_ordering_owner;
SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));
DROP FUNCTION ordering.lock_unused_delivery_photo_source(uuid,text,uuid,uuid,uuid,uuid);
REVOKE USAGE ON SCHEMA ordering FROM planext4u_media_owner;
DO $$ DECLARE relation regclass;
BEGIN
    FOREACH relation IN ARRAY ARRAY['ordering.delivery_proofs'::regclass,'ordering.orders'::regclass,
        'ordering.shipments'::regclass,'ordering.idempotency_records'::regclass] LOOP
        EXECUTE format('DROP TRIGGER private_delivery_photo_write_fence ON %s',relation);
        EXECUTE format('DROP TRIGGER private_delivery_photo_no_truncate ON %s',relation);
    END LOOP;
END $$;
DROP INDEX ordering.unused_delivery_photo_typed_refs,ordering.unused_delivery_photo_order_refs,
    ordering.unused_delivery_photo_shipment_refs,ordering.unused_delivery_photo_replay_refs,
    ordering.unused_delivery_photo_replay_order;
DROP FUNCTION ordering.protect_private_delivery_photo_references(),ordering.private_delivery_photo_locators(jsonb),
    ordering.private_delivery_photo_uuid(jsonb);
RESET ROLE;
