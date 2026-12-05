SET ROLE planext4u_ordering_owner;
DO $$ BEGIN
 IF EXISTS(SELECT 1 FROM ordering.shipments) OR EXISTS(SELECT 1 FROM ordering.shipment_rejection_compensations)
 THEN RAISE EXCEPTION 'merchant shipment records must be preserved before rollback'; END IF;
END $$;
DROP TABLE ordering.shipment_rejection_compensations;
DROP TABLE ordering.shipments;
RESET ROLE;
