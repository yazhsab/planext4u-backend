SET ROLE planext4u_fulfillment_owner;
DO $$ BEGIN
 IF EXISTS (SELECT 1 FROM fulfillment.delivery_sync_outbox WHERE completed_at IS NULL)
 THEN RAISE EXCEPTION 'pending delivery synchronization must be drained before rollback'; END IF;
END $$;
DROP TABLE fulfillment.delivery_sync_outbox;
RESET ROLE;
