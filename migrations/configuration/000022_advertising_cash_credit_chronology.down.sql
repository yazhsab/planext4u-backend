SET ROLE planext4u_configuration_owner;

DROP TRIGGER advertising_cash_credit_effective_time ON configuration.advertising_cash_receipts;
DROP FUNCTION configuration.validate_advertising_cash_credit_time();

RESET ROLE;
