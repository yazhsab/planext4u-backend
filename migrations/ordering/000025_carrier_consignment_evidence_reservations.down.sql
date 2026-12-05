SET ROLE planext4u_ordering_owner;
LOCK TABLE ordering.carrier_consignment_evidence_reservations,ordering.carrier_consignment_governance_receipts IN ACCESS EXCLUSIVE MODE;
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM ordering.carrier_consignment_evidence_reservations)
        OR EXISTS (SELECT 1 FROM ordering.carrier_consignment_governance_receipts) THEN
        RAISE EXCEPTION 'cannot discard carrier consignment governance evidence';
    END IF;
END $$;
DROP TABLE ordering.carrier_consignment_governance_receipts;
DROP FUNCTION ordering.guard_carrier_consignment_governance_receipt();
DROP TABLE ordering.carrier_consignment_evidence_reservations;
DROP FUNCTION ordering.guard_carrier_consignment_evidence_reservation();
RESET ROLE;
