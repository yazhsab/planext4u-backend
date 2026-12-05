SET ROLE planext4u_fulfillment_owner;
ALTER TABLE fulfillment.delivery_tasks ADD COLUMN cod_amount_minor bigint CHECK(cod_amount_minor>=0);
ALTER TABLE fulfillment.delivery_tasks ADD COLUMN cash_collected boolean NOT NULL DEFAULT false;
ALTER TABLE fulfillment.delivery_tasks ADD CONSTRAINT cash_requires_due CHECK(NOT cash_collected OR cod_amount_minor>0);
RESET ROLE;
