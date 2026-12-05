SET ROLE planext4u_configuration_owner;

LOCK TABLE configuration.advertising_cash_receipts,configuration.advertising_cash_adjustments IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM configuration.advertising_cash_adjustments) THEN
        RAISE EXCEPTION 'cannot drop a ledger with reconciled advertising cash adjustments';
    END IF;
END $$;

DROP TRIGGER advertising_cash_receipt_claims ON configuration.advertising_cash_receipts;
DROP TABLE configuration.advertising_cash_adjustments;
DROP FUNCTION configuration.claim_advertising_cash_event();
DROP FUNCTION configuration.validate_advertising_cash_adjustment();
DROP VIEW configuration.advertising_cash_receipt_balances;
DROP TABLE configuration.advertising_cash_source_claims;
DROP TABLE configuration.advertising_cash_change_claims;

RESET ROLE;
