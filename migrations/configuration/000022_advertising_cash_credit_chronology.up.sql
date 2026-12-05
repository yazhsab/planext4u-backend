SET ROLE planext4u_configuration_owner;

CREATE FUNCTION configuration.validate_advertising_cash_credit_time()
RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
    NEW.recorded_at:=clock_timestamp();
    IF (NEW.remittance_finalized_at <= NEW.recorded_at AND NEW.bank_settled_at <= NEW.recorded_at) IS NOT TRUE THEN
        RAISE check_violation USING MESSAGE='advertising cash credit evidence is not effective at recording time',
            CONSTRAINT='advertising_cash_credit_effective_time';
    END IF;
    RETURN NEW;
END $$;
REVOKE ALL ON FUNCTION configuration.validate_advertising_cash_credit_time() FROM PUBLIC;

-- Apply to new credits. Existing immutable evidence and replay are unchanged.
CREATE TRIGGER advertising_cash_credit_effective_time
BEFORE INSERT ON configuration.advertising_cash_receipts
FOR EACH ROW EXECUTE FUNCTION configuration.validate_advertising_cash_credit_time();

RESET ROLE;
