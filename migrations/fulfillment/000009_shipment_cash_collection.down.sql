SET ROLE planext4u_fulfillment_owner;
DO $$ BEGIN IF EXISTS(SELECT 1 FROM fulfillment.delivery_tasks WHERE cod_amount_minor>0) THEN RAISE EXCEPTION 'cash task audit must be archived before rollback'; END IF; END $$;
ALTER TABLE fulfillment.delivery_tasks DROP CONSTRAINT cash_requires_due;
ALTER TABLE fulfillment.delivery_tasks DROP COLUMN cash_collected;
ALTER TABLE fulfillment.delivery_tasks DROP COLUMN cod_amount_minor;
RESET ROLE;
