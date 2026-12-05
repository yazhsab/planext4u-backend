SET ROLE planext4u_configuration_owner;

LOCK TABLE configuration.advertising_cash_receipts IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM configuration.advertising_cash_receipts) THEN
        RAISE EXCEPTION 'cannot drop a ledger with reconciled advertising cash receipts';
    END IF;
END;
$$;
DROP TABLE configuration.advertising_cash_receipts;

RESET ROLE;
