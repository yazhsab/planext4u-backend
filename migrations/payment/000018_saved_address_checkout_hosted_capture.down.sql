SET ROLE planext4u_payment_owner;
DROP FUNCTION payment.saved_address_checkout_hosted_capture_fingerprint(uuid,text,uuid,uuid,text,uuid,text,bigint,text,timestamptz,timestamptz);
REVOKE USAGE ON SCHEMA payment FROM planext4u_commerce_owner;
DROP TRIGGER a_retained_checkout_scope ON payment.wallet_refund_receipts;
DROP TRIGGER a_retained_checkout_scope ON payment.cod_allocations;
DROP TRIGGER a_retained_checkout_scope ON payment.command_records;
DROP TRIGGER a_retained_checkout_scope ON payment.outcome_deliveries;
RESET ROLE;
