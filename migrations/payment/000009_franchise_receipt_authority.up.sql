SET ROLE planext4u_payment_owner;
CREATE VIEW payment.franchise_payment_receipts AS
SELECT id,tenant_id,country,customer_identity_id,order_reference,method,amount_minor,currency
FROM payment.payments p
WHERE status IN ('CAPTURED','RECONCILED') AND (method<>'COD' OR cod_collected_minor=amount_minor)
 AND NOT EXISTS(SELECT 1 FROM payment.refund_allocations r WHERE r.payment_id=p.id);
GRANT SELECT ON payment.franchise_payment_receipts TO planext4u_admin_runtime;
RESET ROLE;
