SET ROLE planext4u_booking_owner;
-- Reviewed deposits conserve points, monetary wallet and provider remainder.
-- Immutable legacy authorizations retain original authority; malformed plans
-- never fall back to legacy payment assumptions.
CREATE FUNCTION booking.valid_reviewed_tender(t jsonb) RETURNS boolean
LANGUAGE plpgsql IMMUTABLE AS $$
DECLARE p jsonb:=t->'Tender'; c jsonb:=t->'Amount'; s jsonb:=t->'Supplier';
 gross numeric; points numeric; point_value numeric; cash numeric; external numeric;
 basis numeric; rate numeric; tier text; currency text;
BEGIN
 IF p IS NULL OR jsonb_typeof(p)<>'object' OR p->>'version'<>'purchase-tender-v1' THEN RETURN false; END IF;
 IF EXISTS(SELECT 1 FROM jsonb_array_elements(jsonb_build_array(p->'gross'->'amount_minor',p->'wallet_points',p->'point_value_minor',p->'cash_wallet_applied'->'amount_minor',p->'external_due'->'amount_minor',p->'cap_basis_minor')) n WHERE jsonb_typeof(n)<>'number') THEN RETURN false; END IF;
 gross:=(p->'gross'->>'amount_minor')::numeric;
 points:=(p->>'wallet_points')::numeric;
 point_value:=(p->>'point_value_minor')::numeric;
 cash:=(p->'cash_wallet_applied'->>'amount_minor')::numeric;
 external:=(p->'external_due'->>'amount_minor')::numeric;
 basis:=(p->>'cap_basis_minor')::numeric;
 tier:=p->>'vendor_tier'; currency:=p->'gross'->>'currency';
 IF NOT COALESCE(gross BETWEEN 1 AND 9007199254740991 AND trunc(gross)=gross
  AND point_value BETWEEN 1 AND 9007199254740991 AND trunc(point_value)=point_value
  AND points BETWEEN 0 AND 9007199254740991 AND trunc(points)=points
  AND cash BETWEEN 0 AND gross AND trunc(cash)=cash
  AND external BETWEEN 0 AND gross AND trunc(external)=external
  AND basis BETWEEN 0 AND 9007199254740991 AND trunc(basis)=basis
  AND points*point_value+cash+external=gross
  AND p->'gross'=c AND p->'wallet_applied'=jsonb_build_object('amount_minor',points*point_value,'currency',currency)
  AND p->'cash_wallet_applied'->>'currency'=currency AND p->'external_due'->>'currency'=currency
  AND currency=CASE t->'Scope'->>'Country' WHEN 'IN' THEN 'INR' WHEN 'NG' THEN 'NGN' END
  AND basis=(c->>'amount_minor')::numeric AND point_value=(t->'Policy'->>'WalletPointValueMinor')::numeric AND tier=s->>'tier'
  AND p->'wallet_points'=COALESCE(t->'Request'->'wallet_points','0'::jsonb)
  AND cash=COALESCE((t->'Request'->>'cash_wallet_minor')::numeric,0)
  AND p->'wallet_redemption_basis_points' IS NOT DISTINCT FROM s->'wallet_redemption_basis_points'
  AND p->>'payment_method'=t->'Request'->>'payment_method'
  AND CASE WHEN external=0 THEN t->'Request'->>'payment_method'='WALLET'
   ELSE t->'Request'->>'payment_method'=CASE currency WHEN 'INR' THEN 'RAZORPAY' WHEN 'NGN' THEN 'PAYSTACK' END END,false) THEN RETURN false; END IF;
 IF points>0 THEN
  IF jsonb_typeof(p->'wallet_redemption_basis_points')<>'number' THEN RETURN false; END IF;
  rate:=(p->>'wallet_redemption_basis_points')::numeric;
  IF NOT COALESCE(trunc(rate)=rate AND points*point_value<=floor(basis*rate/10000)
   AND CASE tier WHEN 'LOCAL_BASIC' THEN rate BETWEEN 100 AND 200
    WHEN 'LOCAL_STANDARD' THEN rate BETWEEN 100 AND 200 WHEN 'LOCAL_PREMIUM' THEN rate BETWEEN 100 AND 200
    WHEN 'PAN_INDIA_BRONZE' THEN rate=2000 WHEN 'PAN_INDIA_SILVER' THEN rate BETWEEN 2000 AND 3000
    WHEN 'PAN_INDIA_GOLD' THEN rate=3000 WHEN 'PAN_INDIA_PLATINUM' THEN rate BETWEEN 3000 AND 4000
    WHEN 'PAN_INDIA_DIAMOND' THEN rate=4000 ELSE false END
   AND EXISTS(SELECT 1 FROM jsonb_array_elements(s->'policy'->'tier_rates') tr
    WHERE tr->>'tier'=tier AND tr->'wallet_redemption_basis_points'=p->'wallet_redemption_basis_points'),false) THEN RETURN false; END IF;
 END IF;
 RETURN true;
EXCEPTION WHEN OTHERS THEN RETURN false;
END $$;


CREATE VIEW booking.reviewed_purchase_terms AS
SELECT b.id,b.tenant_id,b.country,b.customer_identity_id,
 i.authorized_terms->'Tender' IS NOT NULL AS has_tender,
 CASE WHEN booking.valid_reviewed_tender(i.authorized_terms) THEN COALESCE(
 p.terms_valid AND i.authorized_terms->'Offering'=b.offering_snapshot
 AND i.authorized_terms->'Slot'->>'id'=(i.slot_id::text)
 AND i.authorized_terms->'Request'->>'hold_id'=i.hold_id::text
 AND i.authorized_terms->'Scope'=jsonb_build_object('TenantID',b.tenant_id::text,'Country',b.country,'CustomerID',b.customer_identity_id::text)
 AND i.authorized_terms->>'ID'=b.id::text
 AND i.authorized_terms->'Amount'=jsonb_build_object('amount_minor',b.amount_due_minor,'currency',b.currency)
 AND i.authorized_terms->'Tender'->>'payment_method'=b.payment_snapshot->>'method'
 AND i.authorized_terms->'Tender'->'external_due'=b.payment_snapshot->'amount'
 AND i.progress->>'PaymentID'=b.payment_id::text
 AND CASE WHEN (i.authorized_terms->'Tender'->>'wallet_points')::numeric=0 THEN b.wallet_debit_entry_id IS NULL
 ELSE i.progress->>'WalletDebitID'=b.wallet_debit_entry_id::text END,false) ELSE false END AS valid,
 i.authorized_terms->'Tender' AS tender,i.progress
FROM booking.bookings b JOIN booking.purchased_booking_terms p ON p.id=b.id
 LEFT JOIN booking.creation_intents i ON i.id=b.id AND i.tenant_id=b.tenant_id AND i.country=b.country AND i.customer_identity_id=b.customer_identity_id;

CREATE VIEW booking.franchise_cash_tenders AS
SELECT 'BOOKING'::text AS source_kind,p.id,p.tenant_id,p.country,p.customer_identity_id,
 CASE WHEN NOT p.has_tender THEN 0 WHEN p.valid THEN (p.tender->'cash_wallet_applied'->>'amount_minor')::bigint END AS amount_minor,
 CASE WHEN p.valid THEN CASE WHEN (p.tender->'cash_wallet_applied'->>'amount_minor')::numeric>0
  AND p.progress->'Cash'->>'debit_id' ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
  THEN (p.progress->'Cash'->>'debit_id')::uuid END END AS debit_id,
 p.id::text AS source_reference
FROM booking.reviewed_purchase_terms p JOIN booking.bookings b ON b.id=p.id WHERE b.status='COMPLETED';

CREATE OR REPLACE VIEW booking.franchise_revenue_sources AS
SELECT 'BOOKING'::text AS source_kind,b.id,b.tenant_id,b.country,b.customer_identity_id,
 (SELECT min(t.created_at) FROM booking.timeline_events t WHERE t.booking_id=b.id AND t.status='COMPLETED') AS completed_at,
 b.service_address->>'postal_code' AS postal_code,b.currency,
 CASE WHEN p.terms_valid THEN CASE WHEN NOT r.has_tender THEN b.price_minor::numeric WHEN r.valid THEN b.price_minor::numeric-(r.tender->'cash_wallet_applied'->>'amount_minor')::numeric END END AS revenue_minor,
 b.payment_id,CASE WHEN NOT r.has_tender THEN b.amount_due_minor WHEN r.valid THEN (r.tender->'external_due'->>'amount_minor')::bigint END AS expected_payment_minor,b.id::text AS expected_order_reference,
 b.payment_snapshot->>'method' AS payment_method,b.wallet_debit_entry_id AS wallet_debit_id,b.id::text AS wallet_reference,
 CASE WHEN NOT r.has_tender THEN CASE WHEN b.payment_snapshot->>'method'='WALLET' THEN b.amount_due_minor ELSE 0 END WHEN r.valid THEN (r.tender->'wallet_applied'->>'amount_minor')::bigint END AS wallet_tender_minor,
 CASE WHEN NOT r.has_tender THEN CASE WHEN b.payment_snapshot->>'method'<>'WALLET' THEN 0
  WHEN jsonb_typeof(i.authorized_terms->'Policy'->'WalletPointValueMinor')='number' THEN
   CASE WHEN (i.authorized_terms->'Policy'->>'WalletPointValueMinor')::numeric BETWEEN 1 AND 9007199254740991
    AND trunc((i.authorized_terms->'Policy'->>'WalletPointValueMinor')::numeric)=(i.authorized_terms->'Policy'->>'WalletPointValueMinor')::numeric
    THEN ceil(b.amount_due_minor::numeric/(i.authorized_terms->'Policy'->>'WalletPointValueMinor')::numeric)::bigint END END
 WHEN r.valid THEN (r.tender->>'wallet_points')::bigint END AS expected_wallet_points
FROM booking.bookings b JOIN booking.purchased_booking_terms p ON p.id=b.id JOIN booking.reviewed_purchase_terms r ON r.id=b.id
 LEFT JOIN booking.creation_intents i ON i.id=b.id AND i.tenant_id=b.tenant_id AND i.country=b.country AND i.customer_identity_id=b.customer_identity_id
WHERE b.status='COMPLETED';
GRANT SELECT ON booking.reviewed_purchase_terms TO planext4u_booking_runtime,planext4u_admin_runtime,planext4u_fulfillment_runtime;
GRANT SELECT ON booking.franchise_cash_tenders TO planext4u_admin_runtime,planext4u_fulfillment_runtime;
RESET ROLE;
