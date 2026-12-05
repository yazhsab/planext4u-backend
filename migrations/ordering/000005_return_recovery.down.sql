SET ROLE planext4u_ordering_owner;
DO $$ BEGIN IF EXISTS(SELECT 1 FROM ordering.return_compensations) THEN RAISE EXCEPTION 'return compensation audit records must be preserved before rollback'; END IF; END $$;
DROP TABLE ordering.return_compensations;
RESET ROLE;
