SET ROLE planext4u_booking_owner;
CREATE VIEW booking.franchise_revenue_sources AS
SELECT 'BOOKING'::text AS source_kind,b.id,b.tenant_id,b.country,b.customer_identity_id,
 (SELECT min(t.created_at) FROM booking.timeline_events t WHERE t.booking_id=b.id AND t.status='COMPLETED') AS completed_at,
 b.service_address->>'postal_code' AS postal_code,b.currency,b.price_minor::numeric AS revenue_minor,
 b.payment_id,b.amount_due_minor AS expected_payment_minor,b.id::text AS expected_order_reference,
 b.payment_snapshot->>'method' AS payment_method,b.wallet_debit_entry_id AS wallet_debit_id,
 b.id::text AS wallet_reference,
 CASE WHEN b.payment_snapshot->>'method'='WALLET' THEN b.amount_due_minor ELSE 0 END AS wallet_tender_minor,
 CASE WHEN b.payment_snapshot->>'method'<>'WALLET' THEN 0
  WHEN (i.authorized_terms->'Policy'->>'WalletPointValueMinor')::bigint>0
  THEN b.amount_due_minor/(i.authorized_terms->'Policy'->>'WalletPointValueMinor')::bigint + CASE WHEN b.amount_due_minor % (i.authorized_terms->'Policy'->>'WalletPointValueMinor')::bigint>0 THEN 1 ELSE 0 END END AS expected_wallet_points
FROM booking.bookings b LEFT JOIN booking.creation_intents i ON i.id=b.id AND i.tenant_id=b.tenant_id AND i.country=b.country AND i.customer_identity_id=b.customer_identity_id
WHERE b.status='COMPLETED';
CREATE INDEX franchise_booking_completion ON booking.timeline_events(booking_id,created_at) WHERE status='COMPLETED';
GRANT USAGE ON SCHEMA booking TO planext4u_admin_runtime;
GRANT SELECT ON booking.franchise_revenue_sources TO planext4u_admin_runtime;
RESET ROLE;
