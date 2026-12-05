SET ROLE planext4u_commerce_owner;

LOCK TABLE commerce.saved_address_erasure_receipts IN ACCESS EXCLUSIVE MODE;
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM commerce.saved_address_erasure_receipts WHERE retained_product_history_cash) THEN
        RAISE EXCEPTION 'cannot discard saved address cash product closure evidence';
    END IF;
END $$;
DROP FUNCTION commerce.saved_address_erasure_ready();
ALTER FUNCTION commerce.saved_address_erasure_ready_before_cash() RENAME TO saved_address_erasure_ready;
GRANT EXECUTE ON FUNCTION commerce.saved_address_erasure_ready() TO planext4u_admin_runtime;
CREATE OR REPLACE FUNCTION commerce.saved_address_quote_can_redact(p_snapshot jsonb,p_quote_id uuid,p_cutoff timestamptz)
RETURNS boolean LANGUAGE sql STABLE SET search_path=pg_catalog AS $$
    SELECT COALESCE(p_snapshot->>'id'=p_quote_id::text
        AND jsonb_typeof(p_snapshot->'address')='object'
        AND p_snapshot #>> '{address,id}' ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
        AND COALESCE(p_snapshot->>'fulfillment_mode','') IN ('','STANDARD')
        AND jsonb_typeof(p_snapshot->'total')='object'
        AND CASE WHEN p_snapshot->>'expires_at' ~ '(Z|[+-][0-9]{2}:[0-9]{2})$'
            AND pg_input_is_valid(p_snapshot->>'expires_at','timestamp with time zone')
            THEN (p_snapshot->>'expires_at')::timestamptz<=p_cutoff ELSE false END
        AND COALESCE(p_snapshot->'geography_decisions','[]'::jsonb)='[]'::jsonb
        AND p_snapshot-ARRAY['id','cart_revision','items','address','delivery','subtotal','discount','tax','fees',
            'product_tax','platform_fee','platform_fee_tax','delivery_fee','marketplace_commission','wallet_redemption_limit',
            'wallet_applied','wallet_points_redeemed','line_commercial_terms','total','promotion_code','pricing_policy_version',
            'commercial_policy_version','payment_methods','warnings','allowed_actions','expires_at','created_at',
            'fulfillment_mode','geography_decisions']='{}'::jsonb,false);
$$;
REVOKE ALL ON FUNCTION commerce.saved_address_quote_can_redact(jsonb,uuid,timestamptz) FROM PUBLIC;

DROP FUNCTION commerce.saved_address_quote_can_redact_without_cash_purchase(jsonb,uuid,timestamptz);

CREATE OR REPLACE FUNCTION commerce.saved_address_exact_product_fingerprint(p_tenant uuid,p_country text,p_subject uuid,p_cutoff timestamptz)
RETURNS text LANGUAGE plpgsql VOLATILE SET search_path=pg_catalog AS $$
DECLARE fingerprint text;
BEGIN
    fingerprint:=commerce.saved_address_exact_product_fingerprint_v1(p_tenant,p_country,p_subject,p_cutoff);
    IF fingerprint IS NOT NULL THEN RETURN fingerprint; END IF;
    RETURN commerce.saved_address_points_product_fingerprint(p_tenant,p_country,p_subject,p_cutoff);
END $$;
REVOKE ALL ON FUNCTION commerce.saved_address_exact_product_fingerprint(uuid,text,uuid,timestamptz) FROM PUBLIC;

-- Preserve the original Product proof bytes. The new marker is written only
-- for an exact points receipt and stops downgrade from dropping its verifier.
CREATE OR REPLACE FUNCTION commerce.capture_saved_address_product_history()
RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog AS $$
DECLARE fingerprint text; cutoff timestamptz;
BEGIN
    IF current_user<>'planext4u_commerce_owner' THEN RETURN NEW; END IF;
    cutoff:=NEW.erased_at-NEW.retention_days*interval '24 hours';
    fingerprint:=commerce.saved_address_exact_product_fingerprint_v1(NEW.tenant_id,NEW.country,NEW.customer_identity_id,cutoff);
    IF fingerprint IS NULL THEN
        fingerprint:=commerce.saved_address_points_product_fingerprint(NEW.tenant_id,NEW.country,NEW.customer_identity_id,cutoff);
        IF fingerprint IS NULL THEN RAISE check_violation USING MESSAGE='product closure changed during saved address erasure'; END IF;
        NEW.retained_product_history_proof_version:=2;
    END IF;
    IF fingerprint<>'' THEN NEW.retained_product_history_fingerprint:=fingerprint; END IF;
    RETURN NEW;
END $$;

DROP FUNCTION commerce.saved_address_cash_product_fingerprint(uuid,text,uuid,timestamptz);
ALTER TABLE commerce.saved_address_erasure_receipts DROP COLUMN retained_product_history_cash;
RESET ROLE;
