SET ROLE planext4u_configuration_owner;
LOCK TABLE configuration.advertising_geographic_allocations IN ACCESS EXCLUSIVE MODE;
DO $$ BEGIN
    IF EXISTS(SELECT FROM configuration.advertising_geographic_allocations) THEN
        RAISE EXCEPTION 'cannot remove independently approved advertising geographic revenue evidence';
    END IF;
END $$;
DROP VIEW configuration.advertising_geographic_revenue_sources;
DROP VIEW configuration.advertising_geographic_status;
DROP TRIGGER advertising_cash_geographic_credit_fence ON configuration.advertising_cash_receipts;
DROP TRIGGER advertising_cash_geographic_debit_fence ON configuration.advertising_cash_adjustments;
DROP TABLE configuration.advertising_geographic_allocations;
DROP TABLE configuration.advertising_geographic_heads;
DROP TABLE configuration.advertising_geographic_line_identities;
DROP TABLE configuration.advertising_geographic_roots;
DROP FUNCTION configuration.fence_advertising_geographic_cash();
DROP FUNCTION configuration.validate_advertising_geographic_allocation();
DROP FUNCTION configuration.publish_advertising_geographic_allocation();
RESET ROLE;
