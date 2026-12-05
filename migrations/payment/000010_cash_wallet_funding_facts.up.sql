SET ROLE planext4u_payment_owner;
CREATE VIEW payment.cash_wallet_funding_facts AS
 SELECT p.id,p.tenant_id,p.country,p.customer_identity_id,p.order_reference,p.method,p.status,p.amount_minor,p.currency,
 CASE WHEN a.allocation_count>0 THEN a.refunded_minor
 ELSE CASE WHEN p.status='REFUNDED' THEN COALESCE(p.refund_amount_minor,0) ELSE 0 END END AS refunded_minor,
 CASE WHEN a.allocation_count>0 THEN a.pending_minor
 ELSE CASE WHEN p.status IN ('REFUND_REQUESTED','REFUND_SUBMITTED','REFUND_FAILED') THEN COALESCE(p.refund_amount_minor,p.amount_minor) ELSE 0 END END AS pending_refund_minor
 FROM payment.payments p LEFT JOIN LATERAL (
 SELECT count(*) AS allocation_count,COALESCE(sum(r.amount_minor) FILTER(WHERE r.status='REFUNDED'),0)::bigint AS refunded_minor,
 COALESCE(sum(r.amount_minor) FILTER(WHERE r.status<>'REFUNDED'),0)::bigint AS pending_minor
 FROM payment.refund_allocations r WHERE r.payment_id=p.id
 ) a ON true;
GRANT USAGE ON SCHEMA payment TO planext4u_wallet_runtime;
GRANT SELECT ON payment.cash_wallet_funding_facts TO planext4u_wallet_runtime;
RESET ROLE;
