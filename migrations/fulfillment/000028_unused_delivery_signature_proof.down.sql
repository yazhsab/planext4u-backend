SET ROLE planext4u_fulfillment_owner;

DROP FUNCTION fulfillment.private_delivery_signature_unused_after(uuid,text,uuid,uuid,uuid);
DROP INDEX fulfillment.unused_delivery_signature_replay_operation;
DROP INDEX fulfillment.unused_delivery_signature_replay_task;
DROP INDEX fulfillment.unused_delivery_signature_outbox_refs;
DROP INDEX fulfillment.unused_delivery_signature_replay_refs;
DROP INDEX fulfillment.unused_delivery_signature_live_refs;
DROP FUNCTION fulfillment.private_delivery_media_uuid(jsonb);
DROP FUNCTION fulfillment.private_delivery_media_uuid(text);

RESET ROLE;
