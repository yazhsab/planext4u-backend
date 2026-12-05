SET ROLE planext4u_ordering_owner;
DO $$ BEGIN
 IF EXISTS (SELECT 1 FROM ordering.rejection_compensations WHERE completed_at IS NULL)
 THEN RAISE EXCEPTION 'rejection compensation must drain before rollback'; END IF;
END $$;
DROP TABLE ordering.rejection_compensations;
DROP INDEX ordering.ordering_vendor_snapshot_idx;
RESET ROLE;
