SET ROLE planext4u_food_owner;

-- Only new reviewed authorizations use this plan. Historical purchased tenders
-- keep their original representation; malformed new rows remain visible and
-- ineligible instead of becoming exceptions or silently reverting to legacy.
CREATE FUNCTION food.valid_reviewed_tender(t jsonb) RETURNS boolean
LANGUAGE plpgsql IMMUTABLE AS $$
DECLARE p jsonb:=t->'Tender'; c jsonb:=t->'Cart'; s jsonb:=t->'Supplier';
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
  AND p->'gross'=c->'total' AND p->'wallet_applied'=jsonb_build_object('amount_minor',points*point_value,'currency',currency)
  AND p->'cash_wallet_applied'->>'currency'=currency AND p->'external_due'->>'currency'=currency
  AND currency=CASE t->>'Country' WHEN 'IN' THEN 'INR' WHEN 'NG' THEN 'NGN' END
  AND basis=(c->'subtotal'->>'amount_minor')::numeric AND tier=s->>'tier'
  AND p->'wallet_points'=t->'WalletPoints'
  AND p->'wallet_redemption_basis_points' IS NOT DISTINCT FROM s->'wallet_redemption_basis_points'
  AND p->>'payment_method'=t->>'Method'
  AND CASE WHEN external=0 THEN t->>'Method'='WALLET'
   ELSE t->>'Method'=CASE currency WHEN 'INR' THEN 'RAZORPAY' WHEN 'NGN' THEN 'PAYSTACK' END END,false) THEN RETURN false; END IF;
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

CREATE VIEW food.reviewed_purchase_terms AS
SELECT o.id,o.tenant_id,o.country,o.customer_identity_id,
 i.authorized_terms->'Tender' IS NOT NULL AS has_tender,
 CASE WHEN food.valid_reviewed_tender(i.authorized_terms) THEN COALESCE(
  i.state='COMPLETED' AND i.authorized_terms->>'ID'=o.id::text
  AND i.authorized_terms->>'TenantID'=o.tenant_id::text AND i.authorized_terms->>'Country'=o.country
  AND i.authorized_terms->>'CustomerID'=o.customer_identity_id::text
  AND i.authorized_terms->'Cart'->>'id'=o.source_cart_id::text
  AND i.authorized_terms->'Cart'->'restaurant'->>'id'=o.restaurant_id::text
  AND i.authorized_terms->'Cart'->'lines'=o.lines
  AND i.authorized_terms->'Cart'->'subtotal'=jsonb_build_object('amount_minor',o.subtotal_minor,'currency',o.currency)
  AND i.authorized_terms->'Cart'->'delivery_fee'=jsonb_build_object('amount_minor',o.delivery_fee_minor,'currency',o.currency)
  AND i.authorized_terms->'Cart'->'tax'=jsonb_build_object('amount_minor',o.tax_minor,'currency',o.currency)
  AND i.authorized_terms->'Cart'->'total'=jsonb_build_object('amount_minor',o.total_minor,'currency',o.currency)
  AND o.total_minor::numeric=o.subtotal_minor::numeric+o.delivery_fee_minor::numeric+o.tax_minor::numeric
  AND i.authorized_terms->'Cart'->>'pricing_version'=o.pricing_version
  AND i.authorized_terms->>'Method'=o.payment_method AND i.progress->>'PaymentID'=o.payment_reference
  AND CASE WHEN (i.authorized_terms->'Tender'->>'wallet_points')::numeric=0 THEN o.wallet_debit_entry_id IS NULL
   ELSE i.progress->>'WalletDebitID'=o.wallet_debit_entry_id::text END,false) ELSE false END AS valid,
 i.authorized_terms->'Tender' AS tender,i.progress
FROM food.orders o LEFT JOIN food.place_intents i ON i.id=o.id AND i.tenant_id=o.tenant_id AND i.country=o.country AND i.customer_identity_id=o.customer_identity_id;

CREATE VIEW food.franchise_cash_tenders AS
SELECT 'FOOD'::text AS source_kind,p.id,p.tenant_id,p.country,p.customer_identity_id,
 CASE WHEN NOT p.has_tender THEN 0 WHEN p.valid THEN (p.tender->'cash_wallet_applied'->>'amount_minor')::bigint END AS amount_minor,
 CASE WHEN p.valid THEN CASE WHEN (p.tender->'cash_wallet_applied'->>'amount_minor')::numeric>0
  AND p.progress->'Cash'->>'debit_id' ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
  THEN (p.progress->'Cash'->>'debit_id')::uuid END END AS debit_id,
 p.id::text AS source_reference
FROM food.reviewed_purchase_terms p JOIN food.orders o ON o.id=p.id WHERE o.status='DELIVERED';

CREATE OR REPLACE VIEW food.franchise_revenue_sources AS
SELECT 'FOOD'::text AS source_kind,o.id,o.tenant_id,o.country,o.customer_identity_id,
 (SELECT min(t.created_at) FROM food.order_timeline t WHERE t.order_id=o.id AND t.status='DELIVERED') AS completed_at,
 o.postal_code,o.currency,
 CASE WHEN NOT p.has_tender THEN o.total_minor::numeric WHEN p.valid THEN o.total_minor::numeric-(p.tender->'cash_wallet_applied'->>'amount_minor')::numeric END AS revenue_minor,
 CASE WHEN o.payment_reference ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$' THEN o.payment_reference::uuid END AS payment_id,
 CASE WHEN NOT p.has_tender THEN o.total_minor WHEN p.valid THEN (p.tender->'external_due'->>'amount_minor')::bigint END AS expected_payment_minor,
 o.id::text AS expected_order_reference,o.payment_method,o.wallet_debit_entry_id AS wallet_debit_id,o.id::text AS wallet_reference,
 CASE WHEN NOT p.has_tender THEN CASE WHEN o.payment_method='WALLET' THEN o.total_minor ELSE 0 END
  WHEN p.valid THEN (p.tender->'wallet_applied'->>'amount_minor')::bigint END AS wallet_tender_minor,
 CASE WHEN NOT p.has_tender THEN CASE WHEN o.payment_method='WALLET' THEN CASE WHEN jsonb_typeof(i.authorized_terms->'WalletPoints')='number' THEN CASE WHEN (i.authorized_terms->>'WalletPoints')::numeric BETWEEN 1 AND 9007199254740991 AND trunc((i.authorized_terms->>'WalletPoints')::numeric)=(i.authorized_terms->>'WalletPoints')::numeric THEN (i.authorized_terms->>'WalletPoints')::bigint END END ELSE 0 END
  WHEN p.valid THEN (p.tender->>'wallet_points')::bigint END AS expected_wallet_points
FROM food.orders o JOIN food.reviewed_purchase_terms p ON p.id=o.id
 LEFT JOIN food.place_intents i ON i.id=o.id AND i.tenant_id=o.tenant_id AND i.country=o.country AND i.customer_identity_id=o.customer_identity_id
WHERE o.status='DELIVERED';
GRANT SELECT ON food.reviewed_purchase_terms TO planext4u_food_runtime;
GRANT SELECT ON food.franchise_cash_tenders TO planext4u_admin_runtime,planext4u_fulfillment_runtime;
RESET ROLE;
