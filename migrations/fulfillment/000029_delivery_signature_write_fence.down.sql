SET ROLE planext4u_fulfillment_owner;

SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));
LOCK TABLE fulfillment.delivery_tasks,fulfillment.idempotency_records,fulfillment.delivery_sync_outbox IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
        WHERE n.nspname='media' AND c.relname='private_delivery_signature_reference_guard_installed')
    THEN RAISE EXCEPTION 'delivery evidence reference authority is still installed'; END IF;
END $$;

DROP VIEW fulfillment.private_delivery_signature_write_fence_installed;
DROP TRIGGER private_delivery_task_write_fence ON fulfillment.delivery_tasks;
DROP TRIGGER private_delivery_task_no_truncate ON fulfillment.delivery_tasks;
DROP TRIGGER private_delivery_replay_write_fence ON fulfillment.idempotency_records;
DROP TRIGGER private_delivery_replay_no_truncate ON fulfillment.idempotency_records;
DROP TRIGGER private_delivery_outbox_write_fence ON fulfillment.delivery_sync_outbox;
DROP TRIGGER private_delivery_outbox_no_truncate ON fulfillment.delivery_sync_outbox;
DROP FUNCTION fulfillment.protect_private_delivery_references();
DROP FUNCTION fulfillment.require_private_delivery_reference(fulfillment.private_delivery_write_scope,uuid,boolean);
DROP FUNCTION fulfillment.lock_private_delivery_write_keys(uuid[],uuid[]);
DROP FUNCTION fulfillment.private_delivery_outbox_write_scope(uuid,text,uuid,jsonb);
DROP FUNCTION fulfillment.private_delivery_replay_write_scope(uuid,text,uuid,text,jsonb);
DROP TYPE fulfillment.private_delivery_write_scope;

RESET ROLE;
