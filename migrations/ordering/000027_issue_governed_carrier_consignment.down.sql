SET ROLE planext4u_ordering_owner;
LOCK TABLE ordering.carrier_consignment_governance_receipts IN SHARE ROW EXCLUSIVE MODE;
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM ordering.carrier_consignment_governance_receipts) THEN
        RAISE EXCEPTION 'cannot remove carrier issuance with governed approval receipts';
    END IF;
END $$;
DROP FUNCTION ordering.issue_current_carrier_consignment(uuid,text,uuid,text,uuid,uuid);
RESET ROLE;
