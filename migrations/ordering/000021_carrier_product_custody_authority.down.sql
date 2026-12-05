SET ROLE planext4u_ordering_owner;
LOCK TABLE ordering.carrier_product_custody_authorizations IN ACCESS EXCLUSIVE MODE;
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM ordering.carrier_product_custody_authorizations) THEN
        RAISE EXCEPTION 'cannot discard carrier Product consignment approvals';
    END IF;
END $$;
DROP FUNCTION ordering.verify_carrier_product_custody(uuid,text,uuid,uuid,uuid,uuid,bigint,text,uuid,text);
DROP TABLE ordering.carrier_product_custody_authorizations;
DROP FUNCTION ordering.reject_carrier_product_authority_mutation();
RESET ROLE;
