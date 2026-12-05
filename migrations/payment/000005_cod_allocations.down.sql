SET ROLE planext4u_payment_owner;
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM payment.cod_allocations) THEN
        RAISE EXCEPTION 'COD allocation history must be retained; this rollback would remove collection authority';
    END IF;
END $$;
DROP TABLE payment.cod_allocations;
ALTER TABLE payment.payments DROP CONSTRAINT payment_cod_allocation_totals_check;
ALTER TABLE payment.payments DROP COLUMN cod_collected_minor, DROP COLUMN cod_cancelled_minor;
RESET ROLE;
