SET ROLE planext4u_ordering_owner;
DO $$ BEGIN
 IF EXISTS (SELECT 1 FROM ordering.cancellation_compensations )
 THEN RAISE EXCEPTION 'cancellation compensation must drain before rollback'; END IF;
END $$;
DROP TABLE ordering.cancellation_compensations;
RESET ROLE;
