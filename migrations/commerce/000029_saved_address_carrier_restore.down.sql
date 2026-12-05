SET ROLE planext4u_commerce_owner;
SELECT pg_advisory_xact_lock(hashtextextended('saved-address-carrier-closure-v1',0));
LOCK TABLE commerce.saved_address_erasure_receipts IN ACCESS EXCLUSIVE MODE;
DO $$ BEGIN
    IF commerce.saved_address_carrier_history_used() THEN
        RAISE check_violation USING MESSAGE='saved address carrier history requires roll-forward repair';
    END IF;
END $$;
CREATE OR REPLACE FUNCTION commerce.saved_address_exact_product_fingerprint(p_tenant uuid,p_country text,p_subject uuid,p_cutoff timestamptz)
RETURNS text LANGUAGE plpgsql VOLATILE SET search_path=pg_catalog AS $$
DECLARE fingerprint text;
BEGIN
    fingerprint:=commerce.saved_address_exact_product_fingerprint_v1(p_tenant,p_country,p_subject,p_cutoff);
    IF fingerprint IS NOT NULL THEN RETURN fingerprint; END IF;
    fingerprint:=commerce.saved_address_points_product_fingerprint(p_tenant,p_country,p_subject,p_cutoff);
    IF fingerprint IS NOT NULL THEN RETURN fingerprint; END IF;
    fingerprint:=commerce.saved_address_cash_product_fingerprint(p_tenant,p_country,p_subject,p_cutoff);
    IF fingerprint IS NOT NULL THEN RETURN fingerprint; END IF;
    fingerprint:=commerce.saved_address_shipped_product_fingerprint(p_tenant,p_country,p_subject,p_cutoff);
    IF fingerprint IS NOT NULL THEN RETURN fingerprint; END IF;
    fingerprint:=commerce.saved_address_zero_points_product_fingerprint(p_tenant,p_country,p_subject,p_cutoff);
    IF fingerprint IS NOT NULL THEN RETURN fingerprint; END IF;
    fingerprint:=commerce.saved_address_zero_shipped_product_fingerprint(p_tenant,p_country,p_subject,p_cutoff);
    IF fingerprint IS NOT NULL THEN RETURN fingerprint; END IF;
    RETURN commerce.saved_address_cash_shipped_product_fingerprint(p_tenant,p_country,p_subject,p_cutoff);
END $$;
CREATE OR REPLACE FUNCTION commerce.capture_saved_address_product_history()
RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog AS $$
DECLARE fingerprint text; cutoff timestamptz;
BEGIN
    IF current_user<>'planext4u_commerce_owner' THEN RETURN NEW; END IF;
    cutoff:=NEW.erased_at-NEW.retention_days*interval '24 hours';
    fingerprint:=commerce.saved_address_exact_product_fingerprint_v1(NEW.tenant_id,NEW.country,NEW.customer_identity_id,cutoff);
    IF fingerprint IS NULL THEN
        fingerprint:=commerce.saved_address_points_product_fingerprint(NEW.tenant_id,NEW.country,NEW.customer_identity_id,cutoff);
        IF fingerprint IS NOT NULL THEN
            NEW.retained_product_history_proof_version:=2;
        ELSE
            fingerprint:=commerce.saved_address_cash_product_fingerprint(NEW.tenant_id,NEW.country,NEW.customer_identity_id,cutoff);
            IF fingerprint IS NOT NULL THEN
                NEW.retained_product_history_cash:=true;
            ELSE
                fingerprint:=commerce.saved_address_shipped_product_fingerprint(NEW.tenant_id,NEW.country,NEW.customer_identity_id,cutoff);
                IF fingerprint IS NOT NULL THEN
                    NEW.retained_product_history_shipments:=true;
                ELSE
                    fingerprint:=commerce.saved_address_zero_points_product_fingerprint(NEW.tenant_id,NEW.country,NEW.customer_identity_id,cutoff);
                    IF fingerprint IS NOT NULL THEN
                        NEW.retained_product_history_zero_points:=true;
                    ELSE
                        fingerprint:=commerce.saved_address_zero_shipped_product_fingerprint(NEW.tenant_id,NEW.country,NEW.customer_identity_id,cutoff);
                        IF fingerprint IS NOT NULL THEN
                            NEW.retained_product_history_zero_shipped:=true;
                        ELSE
                            fingerprint:=commerce.saved_address_cash_shipped_product_fingerprint(NEW.tenant_id,NEW.country,NEW.customer_identity_id,cutoff);
                            IF fingerprint IS NULL THEN RAISE check_violation USING MESSAGE='product closure changed during saved address erasure'; END IF;
                            NEW.retained_product_history_cash_shipped:=true;
                        END IF;
                    END IF;
                END IF;
            END IF;
        END IF;
    END IF;
    IF fingerprint<>'' THEN NEW.retained_product_history_fingerprint:=fingerprint; END IF;
    RETURN NEW;
END $$;
CREATE OR REPLACE FUNCTION commerce.saved_address_erasure_ready()
RETURNS boolean LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT commerce.saved_address_erasure_ready_before_shipments()
        AND COALESCE(has_function_privilege(current_user,to_regprocedure('ordering.saved_address_shipped_product_history(uuid,text,uuid,timestamptz)'),'EXECUTE'),false)
        AND COALESCE(has_function_privilege(current_user,to_regprocedure('fulfillment.saved_address_delivered_product_shipments_fingerprint(uuid,text,uuid,uuid,jsonb,timestamptz)'),'EXECUTE'),false)
        AND COALESCE(has_function_privilege(current_user,to_regprocedure('ordering.saved_address_cash_shipped_product_history(uuid,text,uuid,timestamptz)'),'EXECUTE'),false);
$$;
REVOKE ALL ON FUNCTION commerce.saved_address_exact_product_fingerprint(uuid,text,uuid,timestamptz) FROM PUBLIC;
REVOKE ALL ON FUNCTION commerce.saved_address_erasure_ready() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION commerce.saved_address_erasure_ready() TO planext4u_admin_runtime;
DROP FUNCTION commerce.saved_address_carrier_product_fingerprint(uuid,text,uuid,timestamptz);
DROP FUNCTION commerce.saved_address_carrier_history_ready();
DROP FUNCTION commerce.saved_address_erasure_ready_before_carrier();
DROP FUNCTION commerce.saved_address_exact_product_fingerprint_before_carrier(uuid,text,uuid,timestamptz);
DROP FUNCTION commerce.saved_address_carrier_history_used();
ALTER TABLE commerce.saved_address_erasure_receipts DROP COLUMN retained_product_history_carrier;
REVOKE USAGE ON SCHEMA commerce FROM planext4u_fulfillment_owner;
RESET ROLE;
