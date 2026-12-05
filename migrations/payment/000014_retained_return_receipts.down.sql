SET ROLE planext4u_payment_owner;
DROP TRIGGER a_retained_source_scope ON payment.reconciliation_exceptions;
DROP TRIGGER a_retained_source_scope ON payment.refund_allocations;
DROP TRIGGER a_retained_source_scope ON payment.payments;
DROP FUNCTION payment.lock_retained_source_scope();
DROP VIEW payment.retained_refund_receipts,payment.retained_payment_sources;
RESET ROLE;
