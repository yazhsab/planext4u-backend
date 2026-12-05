SET ROLE planext4u_booking_owner;
-- Compare JSON numbers without unchecked bigint casts: malformed or missing
-- historical terms remain visible and ineligible instead of aborting a close.
CREATE VIEW booking.purchased_booking_terms AS
SELECT b.id,b.tenant_id,b.country,b.customer_identity_id,COALESCE(
 b.price_minor BETWEEN 1 AND 9007199254740991
 AND b.amount_due_minor BETWEEN 1 AND b.price_minor
 AND b.currency=CASE b.country WHEN 'IN' THEN 'INR' WHEN 'NG' THEN 'NGN' END
 AND b.offering_snapshot->'price'=jsonb_build_object('amount_minor',b.price_minor,'currency',b.currency)
 AND b.offering_snapshot->'advance'->>'currency'=b.currency
 AND CASE WHEN jsonb_typeof(b.offering_snapshot->'advance'->'amount_minor')='number' THEN
   (b.offering_snapshot->'advance'->>'amount_minor')::numeric BETWEEN 0 AND b.price_minor
   AND trunc((b.offering_snapshot->'advance'->>'amount_minor')::numeric)=(b.offering_snapshot->'advance'->>'amount_minor')::numeric
   ELSE false END
 AND CASE b.offering_snapshot->>'payment_mode'
   WHEN 'FULL' THEN b.amount_due_minor=b.price_minor
   WHEN 'ADVANCE' THEN b.offering_snapshot->'advance'=jsonb_build_object('amount_minor',b.amount_due_minor,'currency',b.currency)
   ELSE false END
 AND CASE WHEN i.id IS NULL THEN b.payment_snapshot->>'method' IN ('RAZORPAY','PAYSTACK') ELSE
   i.state='COMPLETED' AND i.authorized_terms->>'ID'=b.id::text
   AND i.authorized_terms->'Scope'=jsonb_build_object('TenantID',b.tenant_id::text,'Country',b.country,'CustomerID',b.customer_identity_id::text)
   AND i.authorized_terms->'Offering'->'price'=b.offering_snapshot->'price'
   AND i.authorized_terms->'Offering'->'advance'=b.offering_snapshot->'advance'
   AND i.authorized_terms->'Offering'->>'payment_mode'=b.offering_snapshot->>'payment_mode'
   AND i.authorized_terms->'Amount'=jsonb_build_object('amount_minor',b.amount_due_minor,'currency',b.currency)
   AND i.authorized_terms->'Request'->>'payment_method'=b.payment_snapshot->>'method'
   AND i.progress->>'PaymentID'=b.payment_id::text
 END,false) AS terms_valid
FROM booking.bookings b LEFT JOIN booking.creation_intents i ON i.id=b.id
 AND i.tenant_id=b.tenant_id AND i.country=b.country AND i.customer_identity_id=b.customer_identity_id;
GRANT SELECT ON booking.purchased_booking_terms TO planext4u_booking_runtime,planext4u_admin_runtime;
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
RESET ROLE;
