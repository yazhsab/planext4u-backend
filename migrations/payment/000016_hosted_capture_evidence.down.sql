SET ROLE planext4u_payment_owner;

LOCK TABLE payment.hosted_capture_evidence IN ACCESS EXCLUSIVE MODE;
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM payment.hosted_capture_evidence) THEN
        RAISE EXCEPTION 'hosted capture evidence must be retained';
    END IF;
END $$;
DROP FUNCTION payment.saved_address_booking_hosted_capture_closed(uuid,text,uuid,uuid,uuid,text,text,bigint,text,timestamptz);
DROP FUNCTION payment.record_hosted_capture_evidence(uuid,text,uuid,uuid,text,text,text,bigint,text,text,text,text,timestamptz);
DROP TABLE payment.hosted_capture_evidence;
DROP FUNCTION payment.reject_hosted_capture_evidence_mutation();

RESET ROLE;
