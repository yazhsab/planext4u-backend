SET ROLE planext4u_commerce_owner;

CREATE FUNCTION commerce.verify_carrier_checkout_retained_funding(
    p_tenant uuid,p_country text,p_customer uuid,p_order uuid,p_snapshot jsonb,p_shipment uuid
) RETURNS text LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    terms record; currency text; method text; reference text; points bigint;
    hosted numeric; applied numeric; cash numeric; gross numeric; point_value numeric;
    payment_proof text; points_proof text; cash_proof text; refunds jsonb;
    cutoff timestamptz:=clock_timestamp(); cash_debit uuid; cash_reservation uuid;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
        OR ('00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[p_tenant,p_customer,p_order])) IS NOT TRUE
        OR (p_country='IN' AND jsonb_typeof(p_snapshot)='object') IS NOT TRUE
        OR p_snapshot?'qcommerce_route'
        OR NOT pg_try_advisory_xact_lock(hashtextextended('franchise:'||p_tenant::text||':'||p_country,0))
    THEN RETURN NULL; END IF;
    currency:=CASE p_country WHEN 'IN' THEN 'INR' ELSE 'NGN' END;
    method:=p_snapshot->>'payment_method'; reference:=p_snapshot->>'checkout_reference';
    hosted:=commerce.saved_address_product_minor(p_snapshot->'total',currency);
    applied:=commerce.saved_address_product_minor(p_snapshot->'wallet_applied',currency);
    cash:=CASE WHEN NOT p_snapshot?'cash_tender' THEN 0
        ELSE commerce.saved_address_product_minor(p_snapshot #> '{cash_tender,amount}',currency) END;
    gross:=commerce.saved_address_product_minor(p_snapshot->'subtotal',currency)
        -commerce.saved_address_product_minor(p_snapshot->'discount',currency)
        +commerce.saved_address_product_minor(p_snapshot->'tax',currency)
        +commerce.saved_address_product_minor(p_snapshot->'fees',currency);
    IF (hosted BETWEEN 0 AND 9007199254740991 AND applied BETWEEN 0 AND 9007199254740991
        AND cash BETWEEN 0 AND 9007199254740991 AND gross BETWEEN 1 AND 9007199254740991
        AND gross=hosted+applied+cash
        AND applied<=commerce.saved_address_product_minor(p_snapshot->'wallet_redemption_limit',currency)
        AND commerce.saved_address_product_minor(p_snapshot->'discount',currency)
            <=commerce.saved_address_product_minor(p_snapshot->'subtotal',currency)
        AND ((hosted=0 AND method='WALLET') OR (hosted>0 AND method=CASE p_country WHEN 'IN' THEN 'RAZORPAY' ELSE 'PAYSTACK' END))
        AND reference ~ '^checkout-[a-f0-9]{16}$') IS NOT TRUE THEN RETURN NULL; END IF;

    SELECT i.id,i.idempotency_key,i.authorized_terms,i.progress,q.snapshot AS quote,q.expires_at,
        r.payment_id,r.reservation_id,r.wallet_debit_id,c.response_payload AS response,
        encode(sha256(convert_to(jsonb_build_array('carrier-checkout-original-v1',i.id,i.idempotency_key,
            i.request_fingerprint,i.authorized_terms,i.progress,extract(epoch FROM i.created_at),extract(epoch FROM i.updated_at),
            q.id,q.request_fingerprint,q.snapshot,extract(epoch FROM q.created_at),extract(epoch FROM q.expires_at),
            r.payment_id,r.order_id,r.reservation_id,r.wallet_debit_id,extract(epoch FROM r.created_at),
            c.response_payload,extract(epoch FROM c.created_at))::text,'UTF8')),'hex') AS fingerprint
    INTO STRICT terms
    FROM commerce.checkout_processes r
    JOIN commerce.checkout_place_intents i ON (i.tenant_id,i.country,i.customer_identity_id)
        =(r.tenant_id,r.country,r.customer_identity_id) AND i.progress->>'payment_id'=r.payment_id::text
    JOIN commerce.checkout_commands c ON (c.tenant_id,c.country,c.customer_identity_id,c.idempotency_key,c.request_fingerprint)
        =(i.tenant_id,i.country,i.customer_identity_id,i.idempotency_key,i.request_fingerprint) AND c.command_type='PLACE'
    JOIN commerce.checkout_quotes q ON (q.tenant_id,q.country,q.customer_identity_id)
        =(i.tenant_id,i.country,i.customer_identity_id) AND q.id::text=i.authorized_terms #>> '{Quote,id}'
    WHERE (r.tenant_id,r.country,r.customer_identity_id,r.order_id,r.process_type)
        =(p_tenant,p_country::char(2),p_customer,p_order,'CHECKOUT')
        AND r.payment_id::text=p_snapshot->>'payment_id'
        AND r.reservation_id::text=p_snapshot->>'reservation_id'
        AND i.state='COMPLETED' AND i.next_attempt_at IS NULL AND i.lease_until IS NULL AND i.lease_token IS NULL
        AND i.request_fingerprint ~ '^[a-f0-9]{64}$'
        AND i.authorized_terms->>'ID'=i.id::text AND i.authorized_terms->>'Key'=i.idempotency_key
        AND i.authorized_terms->'Scope'=jsonb_build_object('TenantID',p_tenant,'Country',p_country,'CustomerID',p_customer)
        AND i.authorized_terms->>'Reference'=reference AND i.authorized_terms->>'Method'=method
        AND i.progress->>'order_id'=p_order::text AND i.progress->>'reservation_id'=r.reservation_id::text
        AND r.recovery_next_at IS NULL AND r.recovery_token IS NULL AND r.recovery_lease_until IS NULL
        AND c.response_payload #>> '{order,id}'=p_order::text AND c.response_payload #> '{order,snapshot}'=p_snapshot
        AND c.response_payload #>> '{payment,id}'=r.payment_id::text
        AND c.response_payload #>> '{payment,order_reference}'=reference
        AND c.response_payload #>> '{payment,method}'=method AND c.response_payload #> '{payment,amount}'=p_snapshot->'total'
        AND c.response_payload #>> '{reservation,id}'=r.reservation_id::text
        AND q.snapshot=i.authorized_terms->'Quote' AND q.snapshot=c.response_payload->'quote'
        AND q.snapshot #>> '{address,id}'=p_snapshot #>> '{address,address_id}'
        AND q.snapshot->'total'=p_snapshot->'total' AND q.snapshot->'wallet_applied'=p_snapshot->'wallet_applied'
        AND q.snapshot->'wallet_redemption_limit'=p_snapshot->'wallet_redemption_limit'
        AND q.snapshot->'subtotal'=p_snapshot->'subtotal' AND q.snapshot->'discount'=p_snapshot->'discount'
        AND q.snapshot->'tax'=p_snapshot->'tax' AND q.snapshot->'fees'=p_snapshot->'fees'
        AND NOT q.snapshot?'qcommerce_route' AND q.address_retired_at IS NULL AND c.address_replay_retired_at IS NULL
        AND isfinite(i.created_at) AND isfinite(i.updated_at) AND i.created_at<=i.updated_at AND i.updated_at<=cutoff
        AND isfinite(q.created_at) AND isfinite(q.expires_at) AND q.created_at<=i.created_at AND i.created_at<q.expires_at
        AND isfinite(r.created_at) AND r.created_at BETWEEN i.created_at AND cutoff
        AND isfinite(c.created_at) AND c.created_at BETWEEN i.created_at AND cutoff
        AND CASE WHEN pg_input_is_valid(q.snapshot->>'expires_at','timestamptz') THEN
            abs(extract(epoch FROM ((q.snapshot->>'expires_at')::timestamptz-q.expires_at)))<=0.000001 END
    FOR UPDATE OF i,r,c,q NOWAIT;

    refunds:=ordering.carrier_retained_refund_terms(p_tenant,p_country,p_customer,p_order,p_shipment,terms.response #> '{order,shipments}');
    IF refunds IS NULL THEN RETURN NULL; END IF;
    IF (jsonb_typeof(terms.quote->'wallet_points_redeemed')='number'
        AND terms.quote->>'wallet_points_redeemed' ~ '^(0|[1-9][0-9]{0,15})$') IS NOT TRUE THEN RETURN NULL; END IF;
    points:=(terms.quote->>'wallet_points_redeemed')::bigint;
    IF points NOT BETWEEN 0 AND 9007199254740991 THEN RETURN NULL; END IF;
    IF points>0 THEN
        IF (terms.authorized_terms->>'PointAuthorizationVersion'='point-purchase-expiry-v1'
            AND terms.authorized_terms #>> '{Policy,WalletPointValueMinor}' ~ '^[1-9][0-9]{0,15}$'
            AND terms.authorized_terms #> '{Policy,WalletPointValueMinor}'=p_snapshot->'wallet_point_value_minor'
            AND terms.response #>> '{wallet_debit,id}'=terms.wallet_debit_id::text
            AND terms.response #>> '{wallet_debit,type}'='DEBIT'
            AND terms.response #>> '{wallet_debit,category}'='CHECKOUT_REDEMPTION'
            AND terms.response #>> '{wallet_debit,source_reference}'=reference
            AND terms.response #> '{wallet_debit,delta_points}'=to_jsonb(-points)) IS NOT TRUE THEN RETURN NULL; END IF;
        point_value:=(terms.authorized_terms #>> '{Policy,WalletPointValueMinor}')::numeric;
        IF points*point_value<>applied THEN RETURN NULL; END IF;
        points_proof:=wallet.verify_carrier_retained_points_debit(p_tenant,p_country,p_customer,
            terms.id,terms.idempotency_key,terms.wallet_debit_id,points,terms.expires_at,cutoff,refunds->'points');
        IF points_proof IS NULL THEN RETURN NULL; END IF;
    ELSIF applied<>0 OR terms.wallet_debit_id IS NOT NULL OR terms.response?'wallet_debit'
        OR terms.authorized_terms?'PointAuthorizationVersion' THEN RETURN NULL; END IF;

    IF cash>0 THEN
        IF (terms.authorized_terms->>'CashAuthorizationVersion'='cash-purchase-expiry-v1'
            AND p_snapshot #>> '{cash_tender,allocation_version}'='minor-units-v1'
            AND p_snapshot #>> '{cash_tender,debit_id}' ~ '^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$'
            AND terms.progress->>'cash_reservation_id' ~ '^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$'
            AND terms.progress->>'cash_debit_id'=p_snapshot #>> '{cash_tender,debit_id}'
            AND terms.quote->'cash_wallet_applied'=p_snapshot #> '{cash_tender,amount}'
            AND terms.response #>> '{cash_wallet_debit,id}'=terms.progress->>'cash_debit_id'
            AND terms.response #>> '{cash_wallet_debit,reservation_id}'=terms.progress->>'cash_reservation_id'
            AND terms.response #>> '{cash_wallet_debit,type}'='DEBIT'
            AND terms.response #>> '{cash_wallet_debit,currency}'=currency
            AND terms.response #> '{cash_wallet_debit,delta_minor}'=to_jsonb(-cash)
            AND terms.response #> '{cash_wallet_debit,source}'=jsonb_build_object('kind','CATALOG','id',reference)) IS NOT TRUE THEN RETURN NULL; END IF;
        cash_reservation:=(terms.progress->>'cash_reservation_id')::uuid;
        cash_debit:=(terms.progress->>'cash_debit_id')::uuid;
        cash_proof:=wallet.verify_carrier_retained_cash_debit(p_tenant,p_country,p_customer,terms.id,terms.idempotency_key,
            cash_reservation,cash_debit,cash::bigint,currency,terms.expires_at,cutoff,refunds->'cash');
        IF cash_proof IS NULL THEN RETURN NULL; END IF;
    ELSIF p_snapshot?'cash_tender' OR terms.quote?'cash_wallet_applied' OR terms.response?'cash_wallet_debit'
        OR terms.authorized_terms?'CashAuthorizationVersion' THEN RETURN NULL; END IF;
    IF terms.progress IS DISTINCT FROM (jsonb_build_object('order_id',p_order,'payment_id',terms.payment_id,'reservation_id',terms.reservation_id)
        ||CASE WHEN points>0 THEN jsonb_build_object('wallet_debit_id',terms.wallet_debit_id) ELSE '{}'::jsonb END
        ||CASE WHEN cash>0 THEN jsonb_build_object('cash_reservation_id',cash_reservation,'cash_debit_id',cash_debit) ELSE '{}'::jsonb END)
    THEN RETURN NULL; END IF;
    payment_proof:=payment.verify_carrier_retained_checkout_payment(p_tenant,p_country,p_customer,terms.id,terms.idempotency_key,
        terms.payment_id,method,hosted::bigint,currency,terms.expires_at,refunds->'payment');
    IF payment_proof IS NULL THEN RETURN NULL; END IF;
    IF points=0 AND cash=0 THEN RETURN payment_proof; END IF;
    RETURN encode(sha256(convert_to(jsonb_build_array('carrier-checkout-funding-v1',terms.fingerprint,payment_proof,
        points_proof,cash_proof,p_snapshot)::text,'UTF8')),'hex');
EXCEPTION WHEN lock_not_available OR no_data_found OR too_many_rows THEN RETURN NULL;
END $$;
REVOKE ALL ON FUNCTION commerce.verify_carrier_checkout_retained_funding(uuid,text,uuid,uuid,jsonb,uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION commerce.verify_carrier_checkout_retained_funding(uuid,text,uuid,uuid,jsonb,uuid) TO planext4u_ordering_owner;

CREATE FUNCTION commerce.carrier_retained_funding_ready() RETURNS boolean
LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    RETURN COALESCE(has_function_privilege(to_regprocedure('ordering.carrier_retained_refund_terms(uuid,text,uuid,uuid,uuid,jsonb)'),'EXECUTE')
        AND has_function_privilege(to_regprocedure('wallet.verify_carrier_retained_points_debit(uuid,text,uuid,uuid,text,uuid,bigint,timestamptz,timestamptz,jsonb)'),'EXECUTE')
        AND has_function_privilege(to_regprocedure('wallet.verify_carrier_retained_cash_debit(uuid,text,uuid,uuid,text,uuid,uuid,bigint,text,timestamptz,timestamptz,jsonb)'),'EXECUTE')
        AND has_function_privilege(to_regprocedure('payment.verify_carrier_retained_checkout_payment(uuid,text,uuid,uuid,text,uuid,text,bigint,text,timestamptz,jsonb)'),'EXECUTE')
        AND commerce.carrier_checkout_funding_ready(),false);
EXCEPTION WHEN undefined_function OR insufficient_privilege THEN RETURN false;
END $$;
REVOKE ALL ON FUNCTION commerce.carrier_retained_funding_ready() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION commerce.carrier_retained_funding_ready() TO planext4u_ordering_owner;
RESET ROLE;
