SET ROLE planext4u_commerce_owner;
SELECT pg_advisory_xact_lock(hashtextextended('saved-address-carrier-closure-v1',0));

ALTER TABLE commerce.saved_address_erasure_receipts ADD COLUMN retained_product_history_carrier boolean
    CHECK (retained_product_history_carrier IS NULL OR (retained_product_history_carrier
        AND retained_product_history_fingerprint IS NOT NULL AND retained_product_history_proof_version IS NULL
        AND retained_product_history_cash IS NULL AND retained_product_history_shipments IS NULL
        AND retained_product_history_zero_points IS NULL AND retained_product_history_zero_shipped IS NULL
        AND retained_product_history_cash_shipped IS NULL));

-- Narrow history guard for every member's Down migration.
GRANT USAGE ON SCHEMA commerce TO planext4u_fulfillment_owner;
CREATE FUNCTION commerce.saved_address_carrier_history_used() RETURNS boolean
LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT EXISTS (SELECT 1 FROM commerce.saved_address_erasure_receipts WHERE retained_product_history_carrier)
$$;
REVOKE ALL ON FUNCTION commerce.saved_address_carrier_history_used() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION commerce.saved_address_carrier_history_used() TO planext4u_fulfillment_owner,planext4u_ordering_owner;

CREATE FUNCTION commerce.saved_address_carrier_history_ready() RETURNS boolean
LANGUAGE plpgsql STABLE SET search_path=pg_catalog AS $$
BEGIN
    RETURN COALESCE(
        has_function_privilege(current_user,to_regprocedure('ordering.saved_address_carrier_product_history(uuid,text,uuid,timestamptz)'),'EXECUTE')
        AND has_function_privilege(current_user,to_regprocedure('ordering.saved_address_carrier_delivery_sources(uuid,text,uuid,uuid,timestamptz)'),'EXECUTE')
        AND has_function_privilege(current_user,to_regprocedure('fulfillment.saved_address_carrier_delivery_fingerprint(uuid,text,uuid,uuid,uuid,text,bigint,text,text,jsonb,timestamptz)'),'EXECUTE')
        AND has_function_privilege(current_user,to_regprocedure('fulfillment.saved_address_carrier_delivery_ready()'),'EXECUTE')
        AND fulfillment.saved_address_carrier_delivery_ready(),false);
EXCEPTION WHEN undefined_function OR insufficient_privilege THEN RETURN false;
END $$;
REVOKE ALL ON FUNCTION commerce.saved_address_carrier_history_ready() FROM PUBLIC;

CREATE FUNCTION commerce.saved_address_exact_product_fingerprint_before_carrier(p_tenant uuid,p_country text,p_subject uuid,p_cutoff timestamptz)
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
REVOKE ALL ON FUNCTION commerce.saved_address_exact_product_fingerprint_before_carrier(uuid,text,uuid,timestamptz) FROM PUBLIC;

CREATE FUNCTION commerce.saved_address_erasure_ready_before_carrier()
RETURNS boolean LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT commerce.saved_address_erasure_ready_before_shipments()
        AND COALESCE(has_function_privilege(current_user,to_regprocedure('ordering.saved_address_shipped_product_history(uuid,text,uuid,timestamptz)'),'EXECUTE'),false)
        AND COALESCE(has_function_privilege(current_user,to_regprocedure('fulfillment.saved_address_delivered_product_shipments_fingerprint(uuid,text,uuid,uuid,jsonb,timestamptz)'),'EXECUTE'),false)
        AND COALESCE(has_function_privilege(current_user,to_regprocedure('ordering.saved_address_cash_shipped_product_history(uuid,text,uuid,timestamptz)'),'EXECUTE'),false);
$$;
REVOKE ALL ON FUNCTION commerce.saved_address_erasure_ready_before_carrier() FROM PUBLIC;

CREATE FUNCTION commerce.saved_address_carrier_product_fingerprint(p_tenant uuid,p_country text,p_subject uuid,p_cutoff timestamptz)
RETURNS text LANGUAGE plpgsql VOLATILE SET search_path=pg_catalog SET TimeZone='UTC' AS $$
DECLARE
    sources jsonb;
    source jsonb;
    closure jsonb:='[]';
    payment_fingerprint text;
    delivery_fingerprint text;
    checkout_fingerprint text;
    wallet_fingerprint text;
    cash_fingerprint text;
    source_count integer;
    row_count integer;
    terms record;
    amount bigint;
    points bigint;
    applied numeric;
    cash_minor numeric;
    gross numeric;
    point_value numeric;
    method text;
    currency text;
BEGIN
    IF p_country IS DISTINCT FROM 'IN' OR NOT commerce.saved_address_carrier_history_ready()
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('saved-address-carrier-closure-v1',0)) THEN RETURN NULL; END IF;
    sources:=ordering.saved_address_carrier_product_history(p_tenant,p_country,p_subject,p_cutoff);
    IF sources IS NULL THEN RETURN NULL; END IF;
    source_count:=jsonb_array_length(sources);
    IF NOT EXISTS (SELECT 1 FROM jsonb_array_elements(sources) AS value
        WHERE jsonb_array_length(value->'carrier_deliveries')>0)
    THEN RETURN NULL; END IF;

    -- Lock rows maintained by older Recovery workers that do not take the
    -- saved-address subject lock. Every known purchase must have one exact
    -- completed intent, recovery process and original PLACE command.
    PERFORM 1 FROM commerce.checkout_place_intents WHERE tenant_id=p_tenant AND country=p_country
        AND customer_identity_id=p_subject LIMIT 251 FOR UPDATE NOWAIT;
    GET DIAGNOSTICS row_count=ROW_COUNT;
    IF row_count<>source_count THEN RETURN NULL; END IF;
    PERFORM 1 FROM commerce.checkout_processes WHERE tenant_id=p_tenant AND country=p_country
        AND customer_identity_id=p_subject AND process_type='CHECKOUT' LIMIT 251 FOR UPDATE NOWAIT;
    GET DIAGNOSTICS row_count=ROW_COUNT;
    IF row_count<>source_count THEN RETURN NULL; END IF;
    PERFORM 1 FROM commerce.checkout_commands WHERE tenant_id=p_tenant AND country=p_country
        AND customer_identity_id=p_subject AND command_type='PLACE' LIMIT 251 FOR UPDATE NOWAIT;
    GET DIAGNOSTICS row_count=ROW_COUNT;
    IF row_count<>source_count THEN RETURN NULL; END IF;

    FOR source IN SELECT value FROM jsonb_array_elements(sources) LOOP
        method:=source->>'method'; currency:=source #>> '{amount,currency}';
        IF (jsonb_typeof(source #> '{amount,amount_minor}')='number'
            AND pg_input_is_valid(source #>> '{amount,amount_minor}','bigint')) IS NOT TRUE THEN RETURN NULL; END IF;
        amount:=(source #>> '{amount,amount_minor}')::bigint;
        points:=(source->>'wallet_points')::bigint;
        cash_minor:=CASE WHEN source->'cash_amount'='null'::jsonb THEN 0
            ELSE commerce.saved_address_product_minor(source->'cash_amount',currency) END;
        IF (amount BETWEEN 0 AND 9007199254740991 AND cash_minor BETWEEN 0 AND 9007199254740991
            AND ((p_country='IN' AND currency='INR' AND (method='RAZORPAY' AND amount>0 OR method='WALLET' AND amount=0)) OR
                 (p_country='NG' AND currency='NGN' AND (method='PAYSTACK' AND amount>0 OR method='WALLET' AND amount=0)))
            AND (amount>0 OR points>0 OR cash_minor>0)) IS NOT TRUE THEN RETURN NULL; END IF;
        applied:=commerce.saved_address_product_minor(source->'wallet_applied',currency);
        gross:=commerce.saved_address_product_minor(source->'subtotal',currency)-commerce.saved_address_product_minor(source->'discount',currency)
            +commerce.saved_address_product_minor(source->'tax',currency)+commerce.saved_address_product_minor(source->'fees',currency);
        IF (gross BETWEEN 1 AND 9007199254740991 AND gross=amount+applied+cash_minor
            AND applied<=commerce.saved_address_product_minor(source->'wallet_redemption_limit',currency)
            AND commerce.saved_address_product_minor(source->'discount',currency)<=commerce.saved_address_product_minor(source->'subtotal',currency)) IS NOT TRUE
        THEN RETURN NULL; END IF;
        IF points>0 THEN
            IF (jsonb_typeof(source->'wallet_point_value_minor')='number'
                AND pg_input_is_valid(source->>'wallet_point_value_minor','bigint')) IS NOT TRUE THEN RETURN NULL; END IF;
            point_value:=(source->>'wallet_point_value_minor')::bigint;
            IF (point_value BETWEEN 1 AND 9007199254740991 AND points*point_value=applied) IS NOT TRUE THEN RETURN NULL; END IF;
        ELSIF applied<>0 THEN RETURN NULL; END IF;

        SELECT i.id,i.idempotency_key,q.expires_at,r.wallet_debit_id,
            CASE WHEN i.progress->>'cash_reservation_id' ~ '^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$'
                THEN (i.progress->>'cash_reservation_id')::uuid END AS cash_reservation_id,
            encode(sha256(convert_to(jsonb_build_array('retained-checkout-carrier-v8',i.id,i.idempotency_key,i.request_fingerprint,
                i.authorized_terms,i.progress,extract(epoch FROM i.created_at),extract(epoch FROM i.updated_at),q.id,
                q.request_fingerprint,q.snapshot,extract(epoch FROM q.created_at),extract(epoch FROM q.expires_at),
                r.payment_id,r.order_id,r.reservation_id,r.wallet_debit_id,extract(epoch FROM r.created_at),
                c.response_payload,extract(epoch FROM c.created_at))::text,'UTF8')),'hex') AS fingerprint
        INTO terms
        FROM commerce.checkout_place_intents i
        JOIN commerce.checkout_processes r ON r.tenant_id=i.tenant_id AND r.country=i.country AND r.customer_identity_id=i.customer_identity_id
            AND r.process_type='CHECKOUT' AND r.payment_id::text=source->>'payment_id'
            AND r.order_id::text=source->>'order_id' AND r.reservation_id::text=source->>'reservation_id'
        JOIN commerce.checkout_commands c ON c.tenant_id=i.tenant_id AND c.country=i.country AND c.customer_identity_id=i.customer_identity_id
            AND c.command_type='PLACE' AND c.idempotency_key=i.idempotency_key AND c.request_fingerprint=i.request_fingerprint
        JOIN commerce.checkout_quotes q ON q.tenant_id=i.tenant_id AND q.country=i.country AND q.customer_identity_id=i.customer_identity_id
            AND q.id::text=i.authorized_terms #>> '{Quote,id}'
        WHERE i.tenant_id=p_tenant AND i.country=p_country AND i.customer_identity_id=p_subject
            AND i.state='COMPLETED' AND i.next_attempt_at IS NULL AND i.lease_until IS NULL AND i.lease_token IS NULL
            AND i.request_fingerprint ~ '^[a-f0-9]{64}$'
            AND i.authorized_terms->>'ID'=i.id::text AND i.authorized_terms->>'Key'=i.idempotency_key
            AND i.authorized_terms->'Scope'=jsonb_build_object('TenantID',p_tenant,'Country',p_country,'CustomerID',p_subject)
            AND i.authorized_terms->>'Reference'=source->>'reference' AND i.authorized_terms->>'Method'=method
            AND CASE WHEN points>0 THEN i.authorized_terms->>'PointAuthorizationVersion'='point-purchase-expiry-v1'
                AND i.authorized_terms #> '{Policy,WalletPointValueMinor}'=source->'wallet_point_value_minor'
                AND r.wallet_debit_id IS NOT NULL
                AND c.response_payload #>> '{wallet_debit,id}'=r.wallet_debit_id::text
                AND c.response_payload #>> '{wallet_debit,type}'='DEBIT'
                AND c.response_payload #>> '{wallet_debit,category}'='CHECKOUT_REDEMPTION'
                AND c.response_payload #>> '{wallet_debit,source_reference}'=source->>'reference'
                AND c.response_payload #> '{wallet_debit,delta_points}'=to_jsonb(-points)
            ELSE NOT i.authorized_terms?'PointAuthorizationVersion' AND r.wallet_debit_id IS NULL
                AND NOT c.response_payload?'wallet_debit' END
            AND isfinite(i.created_at) AND isfinite(i.updated_at) AND i.created_at<=i.updated_at AND i.updated_at<=p_cutoff
            AND r.recovery_next_at IS NULL AND r.recovery_token IS NULL AND r.recovery_lease_until IS NULL
            AND isfinite(r.created_at) AND r.created_at BETWEEN i.created_at AND p_cutoff
            AND c.address_replay_retired_at IS NULL AND isfinite(c.created_at) AND c.created_at BETWEEN i.created_at AND p_cutoff
            AND CASE WHEN cash_minor>0 THEN i.authorized_terms->>'CashAuthorizationVersion'='cash-purchase-expiry-v1'
                AND q.snapshot->'cash_wallet_applied'=source->'cash_amount'
                AND (i.progress->>'cash_reservation_id' ~ '^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$')
                AND c.response_payload #>> '{cash_wallet_debit,id}'=source->>'cash_debit_id'
                AND c.response_payload #>> '{cash_wallet_debit,reservation_id}'=i.progress->>'cash_reservation_id'
                AND c.response_payload #>> '{cash_wallet_debit,type}'='DEBIT'
                AND c.response_payload #>> '{cash_wallet_debit,currency}'=currency
                AND c.response_payload #> '{cash_wallet_debit,delta_minor}'=to_jsonb(-cash_minor)
                AND c.response_payload #> '{cash_wallet_debit,source}'=jsonb_build_object('kind','CATALOG','id',source->>'reference')
            ELSE NOT i.authorized_terms?'CashAuthorizationVersion' AND NOT c.response_payload?'cash_wallet_debit'
                AND NOT q.snapshot?'cash_wallet_applied' END
            AND i.progress=jsonb_build_object('order_id',r.order_id,'payment_id',r.payment_id,'reservation_id',r.reservation_id)
                ||CASE WHEN points>0 THEN jsonb_build_object('wallet_debit_id',r.wallet_debit_id) ELSE '{}'::jsonb END
                ||CASE WHEN cash_minor>0 THEN jsonb_build_object('cash_reservation_id',i.progress->>'cash_reservation_id',
                    'cash_debit_id',source->>'cash_debit_id') ELSE '{}'::jsonb END
            AND c.response_payload #>> '{order,id}'=r.order_id::text
            AND encode(sha256(convert_to((c.response_payload #> '{order,snapshot}')::text,'UTF8')),'hex')=source->>'snapshot_sha256'
            AND c.response_payload #>> '{payment,id}'=r.payment_id::text
            AND c.response_payload #>> '{payment,order_reference}'=source->>'reference'
            AND c.response_payload #>> '{payment,method}'=method AND c.response_payload #> '{payment,amount}'=source->'amount'
            AND c.response_payload #>> '{reservation,id}'=r.reservation_id::text
            AND q.snapshot=i.authorized_terms->'Quote' AND q.snapshot=c.response_payload->'quote'
            AND q.snapshot #>> '{address,id}'=source->>'address_id' AND q.snapshot->'total'=source->'amount'
            AND (amount>0 OR q.snapshot->'payment_methods'='["WALLET"]'::jsonb)
            AND q.snapshot->'wallet_points_redeemed'=to_jsonb(points) AND q.snapshot->'wallet_applied'=source->'wallet_applied'
            AND q.snapshot->'wallet_redemption_limit'=source->'wallet_redemption_limit'
            AND q.snapshot->'subtotal'=source->'subtotal' AND q.snapshot->'discount'=source->'discount'
            AND q.snapshot->'tax'=source->'tax' AND q.snapshot->'fees'=source->'fees'
            AND NOT q.snapshot?'qcommerce_route'
            AND q.address_retired_at IS NULL AND isfinite(q.created_at) AND isfinite(q.expires_at)
            AND q.created_at<=i.created_at AND i.created_at<q.expires_at
            AND CASE WHEN pg_input_is_valid(q.snapshot->>'expires_at','timestamp with time zone')
                THEN abs(extract(epoch FROM ((q.snapshot->>'expires_at')::timestamptz-q.expires_at)))<=0.000001 END
        FOR UPDATE OF q NOWAIT;
        IF NOT FOUND THEN RETURN NULL; END IF;

        checkout_fingerprint:=terms.fingerprint;
        IF amount>0 THEN
            payment_fingerprint:=payment.saved_address_checkout_hosted_capture_fingerprint(p_tenant,p_country,p_subject,
                terms.id,terms.idempotency_key,(source->>'payment_id')::uuid,method,amount,currency,terms.expires_at,p_cutoff);
        ELSE
            payment_fingerprint:=payment.saved_address_checkout_wallet_marker_fingerprint(p_tenant,p_country,p_subject,
                terms.id,terms.idempotency_key,(source->>'payment_id')::uuid,currency,terms.expires_at,p_cutoff);
        END IF;
        IF payment_fingerprint IS NULL THEN RETURN NULL; END IF;
        IF jsonb_array_length(source->'carrier_deliveries')>0 THEN
            delivery_fingerprint:=fulfillment.saved_address_carrier_delivery_fingerprint(p_tenant,p_country,p_subject,
                (source->>'order_id')::uuid,(source->>'payment_id')::uuid,method,amount,currency,source->>'reference',
                source->'carrier_deliveries',p_cutoff);
        ELSIF jsonb_array_length(source->'shipments')=0 THEN
            delivery_fingerprint:=fulfillment.saved_address_delivered_product_fingerprint(p_tenant,p_country,p_subject,
                (source->>'vendor_id')::uuid,(source->>'order_id')::uuid,NULL::uuid,
                (source->>'photo_id')::uuid,(source->>'delivery_event_id')::uuid,p_cutoff);
        ELSE
            delivery_fingerprint:=fulfillment.saved_address_delivered_product_shipments_fingerprint(p_tenant,p_country,p_subject,
                (source->>'order_id')::uuid,source->'shipments',p_cutoff);
        END IF;
        IF delivery_fingerprint IS NULL THEN RETURN NULL; END IF;
        wallet_fingerprint:=NULL;
        IF points>0 THEN
            wallet_fingerprint:=wallet.saved_address_checkout_points_debit_fingerprint(p_tenant,p_country,p_subject,
                terms.id,terms.idempotency_key,terms.wallet_debit_id,points,terms.expires_at,p_cutoff);
            IF wallet_fingerprint IS NULL THEN RETURN NULL; END IF;
        END IF;
        cash_fingerprint:=NULL;
        IF cash_minor>0 THEN
            cash_fingerprint:=wallet.saved_address_catalog_cash_debit_fingerprint(p_tenant,p_country,p_subject,
                terms.id,terms.idempotency_key,terms.cash_reservation_id,(source->>'cash_debit_id')::uuid,
                cash_minor::bigint,currency,terms.expires_at,p_cutoff);
            IF cash_fingerprint IS NULL THEN RETURN NULL; END IF;
        END IF;
        closure:=closure||jsonb_build_array(jsonb_build_array(source->>'order_id',source->>'history_sha256',
            checkout_fingerprint,payment_fingerprint,delivery_fingerprint,wallet_fingerprint,cash_fingerprint));
    END LOOP;
    RETURN encode(sha256(convert_to(jsonb_build_array('saved-address-product-closure-carrier-v8',p_tenant,p_country,p_subject,closure)::text,'UTF8')),'hex');
EXCEPTION WHEN lock_not_available THEN RETURN NULL;
END $$;
REVOKE ALL ON FUNCTION commerce.saved_address_carrier_product_fingerprint(uuid,text,uuid,timestamptz) FROM PUBLIC;


CREATE OR REPLACE FUNCTION commerce.saved_address_exact_product_fingerprint(p_tenant uuid,p_country text,p_subject uuid,p_cutoff timestamptz)
RETURNS text LANGUAGE plpgsql VOLATILE SET search_path=pg_catalog AS $$
DECLARE fingerprint text;
BEGIN
    fingerprint:=commerce.saved_address_exact_product_fingerprint_before_carrier(p_tenant,p_country,p_subject,p_cutoff);
    IF fingerprint IS NOT NULL THEN RETURN fingerprint; END IF;
    RETURN commerce.saved_address_carrier_product_fingerprint(p_tenant,p_country,p_subject,p_cutoff);
END $$;
REVOKE ALL ON FUNCTION commerce.saved_address_exact_product_fingerprint(uuid,text,uuid,timestamptz) FROM PUBLIC;

CREATE OR REPLACE FUNCTION commerce.saved_address_erasure_ready()
RETURNS boolean LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT commerce.saved_address_erasure_ready_before_carrier() AND commerce.saved_address_carrier_history_ready();
$$;
REVOKE ALL ON FUNCTION commerce.saved_address_erasure_ready() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION commerce.saved_address_erasure_ready() TO planext4u_admin_runtime;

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
                            IF fingerprint IS NULL THEN
                                fingerprint:=commerce.saved_address_carrier_product_fingerprint(NEW.tenant_id,NEW.country,NEW.customer_identity_id,cutoff);
                                IF fingerprint IS NULL THEN RAISE check_violation USING MESSAGE='product closure changed during saved address erasure'; END IF;
                                NEW.retained_product_history_carrier:=true;
                            ELSE
                                NEW.retained_product_history_cash_shipped:=true;
                            END IF;
                        END IF;
                    END IF;
                END IF;
            END IF;
        END IF;
    END IF;
    IF fingerprint<>'' THEN NEW.retained_product_history_fingerprint:=fingerprint; END IF;
    RETURN NEW;
END $$;
RESET ROLE;
