SET ROLE planext4u_supply_owner;
LOCK TABLE supply.vendor_bank_replacement_requests IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM supply.vendor_bank_replacement_requests) THEN
        RAISE EXCEPTION 'cannot drop vendor bank replacement request history';
    END IF;
END;
$$;
DROP FUNCTION supply.approve_vendor_bank_replacement(uuid,text,uuid,text,uuid,uuid,bigint,uuid);
DROP FUNCTION supply.vendor_bank_replacement_review(uuid,text,uuid);
DROP FUNCTION supply.cancel_vendor_bank_replacement(uuid,text,uuid,uuid);
DROP FUNCTION supply.submit_vendor_bank_replacement(uuid,text,uuid,uuid,bigint,text);
DROP FUNCTION supply.read_vendor_bank_replacement(uuid,text,uuid,uuid);
DROP FUNCTION supply.vendor_bank_replacement_metadata(supply.vendor_bank_replacement_requests);
DROP TRIGGER guard_vendor_bank_replacement_request ON supply.vendor_bank_replacement_requests;
DROP TRIGGER guard_vendor_bank_replacement_truncate ON supply.vendor_bank_replacement_requests;
DROP FUNCTION supply.guard_vendor_bank_replacement_request();
DROP TRIGGER guard_approved_vendor_bank ON supply.vendor_applications;
DROP TRIGGER guard_approved_vendor_bank_delete ON supply.vendor_applications;
DROP FUNCTION supply.guard_approved_vendor_bank();
DROP TABLE supply.vendor_bank_replacement_requests;
RESET ROLE;
