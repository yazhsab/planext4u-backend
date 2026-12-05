SET ROLE planext4u_payment_owner;
CREATE VIEW payment.franchise_finance_receipts AS
SELECT id,tenant_id,country,amount_minor,currency FROM payment.payments
WHERE status IN ('CAPTURED','RECONCILED') AND (method <> 'COD' OR cod_collected_minor=amount_minor)
 AND NOT EXISTS(SELECT 1 FROM payment.refund_allocations r WHERE r.payment_id=payments.id);
GRANT USAGE ON SCHEMA payment TO planext4u_admin_runtime;
GRANT SELECT ON payment.franchise_finance_receipts TO planext4u_admin_runtime;
RESET ROLE;
