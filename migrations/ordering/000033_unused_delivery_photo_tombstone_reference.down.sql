SET ROLE planext4u_ordering_owner;
SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
        WHERE n.nspname='media' AND c.relname='unused_delivery_photo_tombstone_guard_installed') THEN
        IF media.has_unused_delivery_photo_tombstone_history() IS DISTINCT FROM false THEN
            RAISE SQLSTATE 'P4M01' USING MESSAGE='delivery photo tombstone history prevents reversal';
        END IF;
    END IF;
END $$;
DROP FUNCTION ordering.unused_delivery_photo_fences_ready();
DROP FUNCTION ordering.lock_unused_delivery_photo_retained_at(uuid,text,uuid,uuid,uuid,uuid);
DROP TRIGGER reject_tombstoned_delivery_photo_references ON ordering.orders;
DROP TRIGGER reject_tombstoned_delivery_photo_references ON ordering.shipments;
DROP TRIGGER reject_tombstoned_delivery_photo_references ON ordering.delivery_proofs;
DROP TRIGGER reject_tombstoned_delivery_photo_references ON ordering.idempotency_records;
DROP FUNCTION ordering.reject_tombstoned_delivery_photo_references();
RESET ROLE;
