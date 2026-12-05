SET ROLE planext4u_booking_owner;
CREATE OR REPLACE VIEW booking.franchise_revenue_sources AS
SELECT 'BOOKING'::text AS source_kind,b.id,b.tenant_id,b.country,b.customer_identity_id,
 (SELECT min(t.created_at) FROM booking.timeline_events t WHERE t.booking_id=b.id AND t.status='COMPLETED') AS completed_at,
 b.service_address->>'postal_code' AS postal_code,b.currency,
 CASE WHEN p.terms_valid THEN b.price_minor::numeric END AS revenue_minor,
 b.payment_id,b.amount_due_minor AS expected_payment_minor,b.id::text AS expected_order_reference,
 b.payment_snapshot->>'method' AS payment_method,b.wallet_debit_entry_id AS wallet_debit_id,
 b.id::text AS wallet_reference,
 CASE WHEN b.payment_snapshot->>'method'='WALLET' THEN b.amount_due_minor ELSE 0 END AS wallet_tender_minor,
 CASE WHEN b.payment_snapshot->>'method'<>'WALLET' THEN 0
  WHEN jsonb_typeof(i.authorized_terms->'Policy'->'WalletPointValueMinor')='number' THEN
   CASE WHEN (i.authorized_terms->'Policy'->>'WalletPointValueMinor')::numeric BETWEEN 1 AND 9007199254740991
    AND trunc((i.authorized_terms->'Policy'->>'WalletPointValueMinor')::numeric)=(i.authorized_terms->'Policy'->>'WalletPointValueMinor')::numeric
    THEN ceil(b.amount_due_minor::numeric/(i.authorized_terms->'Policy'->>'WalletPointValueMinor')::numeric)::bigint END
 END AS expected_wallet_points
FROM booking.bookings b JOIN booking.purchased_booking_terms p ON p.id=b.id
 LEFT JOIN booking.creation_intents i ON i.id=b.id AND i.tenant_id=b.tenant_id AND i.country=b.country AND i.customer_identity_id=b.customer_identity_id
WHERE b.status='COMPLETED';
DROP VIEW booking.franchise_cash_tenders;
DROP VIEW booking.reviewed_purchase_terms;
DROP FUNCTION booking.valid_reviewed_tender(jsonb);
RESET ROLE;
