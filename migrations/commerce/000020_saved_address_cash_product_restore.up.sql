SET ROLE planext4u_commerce_owner;

-- The original whitelist is still authoritative for every redactable copy.
-- A cash quote passes the inventory check only as a retained purchase proven
-- by its exact immutable intent and placement replay. Existing removal and
-- restore checks forbid deleting any such purchased quote.
CREATE FUNCTION commerce.saved_address_quote_can_redact_without_cash_purchase(p_snapshot jsonb,p_quote_id uuid,p_cutoff timestamptz)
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
REVOKE ALL ON FUNCTION commerce.saved_address_quote_can_redact_without_cash_purchase(jsonb,uuid,timestamptz) FROM PUBLIC;

CREATE OR REPLACE FUNCTION commerce.saved_address_quote_can_redact(p_snapshot jsonb,p_quote_id uuid,p_cutoff timestamptz)
RETURNS boolean LANGUAGE sql STABLE SET search_path=pg_catalog AS $$
    SELECT commerce.saved_address_quote_can_redact_without_cash_purchase(p_snapshot,p_quote_id,p_cutoff)
        OR (p_snapshot?'cash_wallet_applied' AND
            commerce.saved_address_quote_can_redact_without_cash_purchase(p_snapshot-'cash_wallet_applied',p_quote_id,p_cutoff)
            AND EXISTS (SELECT 1 FROM commerce.checkout_quotes q JOIN commerce.checkout_place_intents i
                ON (i.tenant_id,i.country,i.customer_identity_id)=(q.tenant_id,q.country,q.customer_identity_id)
                AND i.authorized_terms->'Quote'=q.snapshot
            JOIN commerce.checkout_commands c ON (c.tenant_id,c.country,c.customer_identity_id)=(i.tenant_id,i.country,i.customer_identity_id)
                AND c.command_type='PLACE' AND c.idempotency_key=i.idempotency_key AND c.request_fingerprint=i.request_fingerprint
            WHERE q.id=p_quote_id AND q.snapshot=p_snapshot AND q.address_retired_at IS NULL
                AND i.state='COMPLETED' AND i.authorized_terms->>'CashAuthorizationVersion'='cash-purchase-expiry-v1'
                AND c.address_replay_retired_at IS NULL AND c.response_payload->'quote'=q.snapshot
                AND c.response_payload #>> '{cash_wallet_debit,id}'=i.progress->>'cash_debit_id'
                AND c.response_payload #>> '{cash_wallet_debit,reservation_id}'=i.progress->>'cash_reservation_id'
                AND NOT EXISTS (SELECT 1 FROM commerce.saved_address_erasure_receipts r
                    JOIN commerce.saved_address_restore_manifests m USING(change_id)
                    WHERE (r.tenant_id,r.country,r.customer_identity_id)=(q.tenant_id,q.country,q.customer_identity_id)
                        AND p_quote_id=ANY(m.quote_ids))));
$$;
REVOKE ALL ON FUNCTION commerce.saved_address_quote_can_redact(jsonb,uuid,timestamptz) FROM PUBLIC;

CREATE FUNCTION commerce.saved_address_cash_product_fingerprint(p_tenant uuid,p_country text,p_subject uuid,p_cutoff timestamptz)
RETURNS text LANGUAGE plpgsql VOLATILE SET search_path=pg_catalog AS $$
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
    sources:=ordering.saved_address_cash_product_history(p_tenant,p_country,p_subject,p_cutoff);
    IF sources IS NULL THEN RETURN NULL; END IF;
    source_count:=jsonb_array_length(sources);
    IF NOT EXISTS (SELECT 1 FROM jsonb_array_elements(sources) AS value WHERE value->'cash_amount'<>'null'::jsonb)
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
            AND (amount>0 OR (points=0 AND cash_minor>0))) IS NOT TRUE THEN RETURN NULL; END IF;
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
            encode(sha256(convert_to(jsonb_build_array('retained-checkout-cash-v3',i.id,i.idempotency_key,i.request_fingerprint,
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
        delivery_fingerprint:=fulfillment.saved_address_delivered_product_fingerprint(p_tenant,p_country,p_subject,
            (source->>'vendor_id')::uuid,(source->>'order_id')::uuid,NULL::uuid,
            (source->>'photo_id')::uuid,(source->>'delivery_event_id')::uuid,p_cutoff);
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
    RETURN encode(sha256(convert_to(jsonb_build_array('saved-address-product-closure-cash-v3',p_tenant,p_country,p_subject,closure)::text,'UTF8')),'hex');
EXCEPTION WHEN lock_not_available THEN RETURN NULL;
END $$;
REVOKE ALL ON FUNCTION commerce.saved_address_cash_product_fingerprint(uuid,text,uuid,timestamptz) FROM PUBLIC;

CREATE OR REPLACE FUNCTION commerce.saved_address_exact_product_fingerprint(p_tenant uuid,p_country text,p_subject uuid,p_cutoff timestamptz)
RETURNS text LANGUAGE plpgsql VOLATILE SET search_path=pg_catalog AS $$
DECLARE fingerprint text;
BEGIN
    fingerprint:=commerce.saved_address_exact_product_fingerprint_v1(p_tenant,p_country,p_subject,p_cutoff);
    IF fingerprint IS NOT NULL THEN RETURN fingerprint; END IF;
    fingerprint:=commerce.saved_address_points_product_fingerprint(p_tenant,p_country,p_subject,p_cutoff);
    IF fingerprint IS NOT NULL THEN RETURN fingerprint; END IF;
    RETURN commerce.saved_address_cash_product_fingerprint(p_tenant,p_country,p_subject,p_cutoff);
END $$;
REVOKE ALL ON FUNCTION commerce.saved_address_exact_product_fingerprint(uuid,text,uuid,timestamptz) FROM PUBLIC;

-- Keep existing proof bytes and mark only receipts issued through the cash verifier.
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
            IF fingerprint IS NULL THEN RAISE check_violation USING MESSAGE='product closure changed during saved address erasure'; END IF;
            NEW.retained_product_history_cash:=true;
        END IF;
    END IF;
    IF fingerprint<>'' THEN NEW.retained_product_history_fingerprint:=fingerprint; END IF;
    RETURN NEW;
END $$;

ALTER FUNCTION commerce.saved_address_erasure_ready() RENAME TO saved_address_erasure_ready_before_cash;
REVOKE EXECUTE ON FUNCTION commerce.saved_address_erasure_ready_before_cash() FROM planext4u_admin_runtime;
CREATE FUNCTION commerce.saved_address_erasure_ready()
RETURNS boolean LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT commerce.saved_address_erasure_ready_before_cash()
        AND COALESCE(has_function_privilege(current_user,to_regprocedure('ordering.saved_address_cash_product_history(uuid,text,uuid,timestamptz)'),'EXECUTE'),false)
        AND COALESCE(has_function_privilege(current_user,to_regprocedure('wallet.saved_address_catalog_cash_debit_fingerprint(uuid,text,uuid,uuid,text,uuid,uuid,bigint,text,timestamptz,timestamptz)'),'EXECUTE'),false)
        AND COALESCE(has_function_privilege(current_user,to_regprocedure('payment.saved_address_checkout_wallet_marker_fingerprint(uuid,text,uuid,uuid,text,uuid,text,timestamptz,timestamptz)'),'EXECUTE'),false)
        AND COALESCE(has_function_privilege('planext4u_wallet_owner',to_regprocedure('payment.saved_address_cash_topup_funding_fingerprint(uuid,text,uuid,uuid,uuid,text,bigint,text,timestamptz,timestamptz)'),'EXECUTE'),false);
$$;
REVOKE ALL ON FUNCTION commerce.saved_address_erasure_ready() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION commerce.saved_address_erasure_ready() TO planext4u_admin_runtime;

ALTER TABLE commerce.saved_address_erasure_receipts ADD COLUMN retained_product_history_cash boolean
    CHECK (retained_product_history_cash IS NULL OR (retained_product_history_cash AND
        retained_product_history_fingerprint IS NOT NULL AND retained_product_history_proof_version IS NULL));
RESET ROLE;
