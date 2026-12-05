SET ROLE planext4u_ordering_owner;

-- pgx encodes binary timestamps by truncating nanoseconds to microseconds.
-- JSON retains the original RFC3339Nano value; trim before PostgreSQL parses
-- it, since the text parser would round the seventh fractional digit instead.
CREATE FUNCTION ordering.carrier_retained_receipt_time(value text) RETURNS timestamptz
LANGUAGE sql IMMUTABLE SET search_path=pg_catalog AS $$
    SELECT CASE WHEN value ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,9})?(Z|[+-][0-9]{2}:[0-9]{2})$'
        AND pg_input_is_valid(value,'timestamptz')
        THEN regexp_replace(value,'(\.[0-9]{6})[0-9]+(Z|[+-][0-9]{2}:[0-9]{2})$','\1\2')::timestamptz END
$$;
REVOKE ALL ON FUNCTION ordering.carrier_retained_receipt_time(text) FROM PUBLIC;

-- Both new source relations participate in the same scoped financial lock
-- used by returns, original checkout records and refund writers.
CREATE FUNCTION ordering.lock_carrier_retained_shipment_scope() RETURNS trigger
LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
    IF TG_OP='UPDATE' AND (NEW.tenant_id,NEW.country,NEW.customer_identity_id,NEW.vendor_identity_id,NEW.order_id)
        IS DISTINCT FROM (OLD.tenant_id,OLD.country,OLD.customer_identity_id,OLD.vendor_identity_id,OLD.order_id)
    THEN RAISE check_violation USING MESSAGE='carrier retained shipment scope is immutable'; END IF;
    IF TG_OP='DELETE' THEN
        PERFORM pg_advisory_xact_lock_shared(hashtextextended('franchise:'||OLD.tenant_id::text||':'||OLD.country,0));
        RETURN OLD;
    END IF;
    PERFORM pg_advisory_xact_lock_shared(hashtextextended('franchise:'||NEW.tenant_id::text||':'||NEW.country,0));
    RETURN NEW;
END $$;
REVOKE ALL ON FUNCTION ordering.lock_carrier_retained_shipment_scope() FROM PUBLIC;
CREATE TRIGGER a_carrier_retained_source_scope BEFORE INSERT OR UPDATE OR DELETE ON ordering.shipments
    FOR EACH ROW EXECUTE FUNCTION ordering.lock_carrier_retained_shipment_scope();
CREATE TRIGGER a_carrier_retained_source_scope BEFORE INSERT OR UPDATE OR DELETE ON ordering.shipment_rejection_compensations
    FOR EACH ROW EXECUTE FUNCTION ordering.lock_carrier_retained_shipment_scope();
ALTER TABLE ordering.shipments ENABLE ALWAYS TRIGGER a_carrier_retained_source_scope;
ALTER TABLE ordering.shipment_rejection_compensations ENABLE ALWAYS TRIGGER a_carrier_retained_source_scope;

CREATE FUNCTION ordering.carrier_retained_integer(value jsonb,maximum bigint) RETURNS numeric
LANGUAGE sql IMMUTABLE SET search_path=pg_catalog AS $$
    SELECT CASE WHEN jsonb_typeof(value)='number' AND value::text ~ '^(0|[1-9][0-9]{0,15})$'
        THEN CASE WHEN value::text::numeric<=maximum THEN value::text::numeric END END
$$;
REVOKE ALL ON FUNCTION ordering.carrier_retained_integer(jsonb,bigint) FROM PUBLIC;

-- Only Commerce may supply the immutable PLACE-response partitions. No browser
-- amount, return status or approximate refund total is financial authority.
CREATE FUNCTION ordering.carrier_retained_refund_terms(
    p_tenant uuid,p_country text,p_customer uuid,p_order uuid,p_shipment uuid,p_original jsonb
) RETURNS jsonb LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    o ordering.orders%ROWTYPE; part ordering.shipments%ROWTYPE; r record;
    original jsonb; target jsonb; copy jsonb; line jsonb; item jsonb; unit jsonb;
    variants jsonb:='{}'; prior jsonb:='{}'; seen jsonb; mutable text[]:=ARRAY['revision','status','allowed_actions','timeline','proof','refund_state','updated_at'];
    payments jsonb:='[]'; points jsonb:='[]'; cash jsonb:='[]';
    quantity numeric; previous numeric; bought numeric; price numeric; discount numeric; tax numeric; line_points numeric;
    gross numeric; returned_points numeric; returned_cash numeric; provider_minor numeric; delta numeric; value numeric;
    original_points numeric:=0; original_cash numeric:=0; original_provider numeric:=0;
    total_points numeric:=0; total_cash numeric:=0; total_provider numeric:=0; point_value numeric;
    active boolean:=false; cutoff timestamptz:=clock_timestamp(); cases integer:=0;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' OR p_country IS DISTINCT FROM 'IN'
        OR ('00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[p_tenant,p_customer,p_order,p_shipment])) IS NOT TRUE
        OR jsonb_typeof(p_original) IS DISTINCT FROM 'array'
        OR NOT pg_try_advisory_xact_lock(hashtextextended('franchise:'||p_tenant::text||':'||p_country,0)) THEN RETURN NULL; END IF;
    IF jsonb_array_length(p_original) NOT BETWEEN 2 AND 250 THEN RETURN NULL; END IF;
    SELECT x.* INTO o FROM ordering.orders x WHERE (x.id,x.tenant_id,x.country,x.customer_identity_id)
        =(p_order,p_tenant,p_country::char(2),p_customer) FOR UPDATE NOWAIT;
    IF NOT FOUND OR o.state_snapshot->'snapshot' IS DISTINCT FROM o.checkout_snapshot
        OR o.state_snapshot->>'id' IS DISTINCT FROM p_order::text OR o.state_snapshot->>'status' IS DISTINCT FROM o.status
        OR o.state_snapshot->'revision' IS DISTINCT FROM to_jsonb(o.revision)
        OR jsonb_typeof(o.state_snapshot->'shipments') IS DISTINCT FROM 'array'
        OR jsonb_typeof(o.checkout_snapshot->'lines') IS DISTINCT FROM 'array'
        OR (o.checkout_snapshot->>'product_tax_treatment' IN ('INCLUSIVE','EXCLUSIVE')) IS NOT TRUE THEN RETURN NULL; END IF;
    IF jsonb_array_length(o.checkout_snapshot->'lines') NOT BETWEEN 1 AND 250
        OR jsonb_array_length(o.state_snapshot->'shipments')<>jsonb_array_length(p_original)
        OR (SELECT count(*) FROM ordering.shipments s WHERE s.order_id=p_order)<>jsonb_array_length(p_original)
        OR (SELECT count(DISTINCT s->>'id') FROM jsonb_array_elements(p_original) s)<>jsonb_array_length(p_original)
        OR (SELECT count(DISTINCT s->>'vendor_id') FROM jsonb_array_elements(p_original) s)<>jsonb_array_length(p_original)
    THEN RETURN NULL; END IF;
    point_value:=ordering.carrier_retained_integer(COALESCE(o.checkout_snapshot->'wallet_point_value_minor','0'::jsonb),9007199254740991);
    IF point_value IS NULL THEN RETURN NULL; END IF;
    FOR original IN SELECT x FROM jsonb_array_elements(p_original) x LOOP
        SELECT s.* INTO part FROM ordering.shipments s WHERE s.order_id=p_order AND s.id::text=original->>'id'
            AND (s.tenant_id,s.country,s.customer_identity_id)=(p_tenant,p_country::char(2),p_customer)
            AND s.vendor_identity_id::text=original->>'vendor_id' FOR UPDATE NOWAIT;
        IF NOT FOUND OR (part.state_snapshot-mutable) IS DISTINCT FROM (original-mutable)
            OR part.state_snapshot->>'id' IS DISTINCT FROM part.id::text
            OR part.state_snapshot->>'status' IS DISTINCT FROM part.status
            OR part.state_snapshot->'revision' IS DISTINCT FROM to_jsonb(part.revision)
            OR original->'lines' IS DISTINCT FROM (SELECT jsonb_agg(x ORDER BY n)
                FROM jsonb_array_elements(o.checkout_snapshot->'lines') WITH ORDINALITY AS l(x,n) WHERE x->>'vendor_id'=original->>'vendor_id')
            OR (SELECT COALESCE(sum(ordering.carrier_retained_integer(COALESCE(x->'wallet_points','0'::jsonb),9007199254740991)),0)
                FROM jsonb_array_elements(original->'lines') x) IS DISTINCT FROM ordering.carrier_retained_integer(original->'wallet_points',9007199254740991)
            OR (SELECT count(*) FROM jsonb_array_elements(o.state_snapshot->'shipments') x WHERE x=part.state_snapshot)<>1
            OR NOT (isfinite(part.created_at) AND isfinite(part.updated_at) AND part.created_at<=part.updated_at AND part.updated_at<=cutoff)
        THEN RETURN NULL; END IF;
        value:=ordering.carrier_retained_integer(original->'wallet_points',9007199254740991);
        delta:=CASE WHEN original?'cash_wallet_applied' THEN ordering.saved_address_shipment_minor(original->'cash_wallet_applied','INR') ELSE 0 END;
        provider_minor:=ordering.saved_address_shipment_minor(original->'amount_due','INR');
        IF value IS NULL OR delta IS NULL OR provider_minor IS NULL OR value*point_value+delta+provider_minor
            IS DISTINCT FROM ordering.saved_address_shipment_minor(original->'total','INR') THEN RETURN NULL; END IF;
        original_points:=original_points+value; original_cash:=original_cash+delta; original_provider:=original_provider+provider_minor;
        IF part.id=p_shipment THEN
            IF part.status<>'READY_FOR_HANDOVER' OR part.state_snapshot ?| ARRAY['proof','refund_state'] THEN RETURN NULL; END IF;
            target:=original;
        ELSIF part.status='REJECTED' THEN
            IF EXISTS (SELECT 1 FROM ordering.shipment_rejection_compensations c WHERE
                (c.shipment_id,c.order_id,c.tenant_id,c.country,c.customer_identity_id,c.vendor_identity_id)
                =(part.id,p_order,p_tenant,p_country::char(2),p_customer,part.vendor_identity_id)
                AND isfinite(c.completed_at) AND c.completed_at BETWEEN c.created_at AND cutoff AND c.lease_until IS NULL AND c.lease_token IS NULL)
            THEN
                IF value>0 THEN points:=points||jsonb_build_array(jsonb_build_object('key','shipment-rejection-'||part.id||'-wallet','source_reference',part.id,'points',value)); END IF;
                IF delta>0 THEN cash:=cash||jsonb_build_array(jsonb_build_object('key','shipment-rejection-'||part.id||'-cash','minor',delta)); END IF;
                IF provider_minor>0 THEN payments:=payments||jsonb_build_array(jsonb_build_object('key',part.id,'minor',provider_minor,'reason','Merchant rejected the shipment')); END IF;
                total_points:=total_points+value; total_cash:=total_cash+delta; total_provider:=total_provider+provider_minor;
            END IF;
        END IF;
    END LOOP;
    IF target IS NULL OR original_provider IS DISTINCT FROM ordering.saved_address_shipment_minor(o.checkout_snapshot->'total','INR')
        OR original_cash IS DISTINCT FROM (CASE WHEN o.checkout_snapshot?'cash_tender' THEN ordering.saved_address_shipment_minor(o.checkout_snapshot #> '{cash_tender,amount}','INR') ELSE 0 END)
        OR original_points*point_value IS DISTINCT FROM ordering.saved_address_shipment_minor(o.checkout_snapshot->'wallet_applied','INR')
        OR (original_points>0 AND (point_value<1 OR o.checkout_snapshot->>'wallet_allocation_version' IS DISTINCT FROM 'per-unit-v1')) THEN RETURN NULL; END IF;
    FOR line IN SELECT x FROM jsonb_array_elements(o.checkout_snapshot->'lines') x LOOP
        IF (line->>'variant_id' ~ '^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$') IS NOT TRUE
            OR variants ? (line->>'variant_id') OR (SELECT count(*) FROM jsonb_array_elements(p_original) s WHERE s->>'vendor_id'=line->>'vendor_id')<>1
        THEN RETURN NULL; END IF;
        quantity:=ordering.carrier_retained_integer(line->'quantity',10000);
        price:=ordering.saved_address_shipment_minor(line->'unit_price','INR');
        discount:=ordering.carrier_retained_integer(line->'discount_minor',9007199254740991);
        tax:=ordering.carrier_retained_integer(line->'tax_minor',9007199254740991);
        line_points:=ordering.carrier_retained_integer(COALESCE(line->'wallet_points','0'::jsonb),9007199254740991);
        IF quantity IS NULL OR quantity<1 OR price IS NULL OR discount IS NULL OR tax IS NULL OR line_points IS NULL
            OR quantity*price>9007199254740991 OR discount>quantity*price THEN RETURN NULL; END IF;
        variants:=variants||jsonb_build_object(line->>'variant_id',line);
    END LOOP;
    IF o.checkout_snapshot?'cash_tender' THEN
        IF jsonb_typeof(o.checkout_snapshot #> '{cash_tender,units}') IS DISTINCT FROM 'array' THEN RETURN NULL; END IF;
        IF jsonb_array_length(o.checkout_snapshot #> '{cash_tender,units}')<>jsonb_array_length(o.checkout_snapshot->'lines') THEN RETURN NULL; END IF;
        seen:='{}';
        FOR unit IN SELECT x FROM jsonb_array_elements(o.checkout_snapshot #> '{cash_tender,units}') x LOOP
            IF NOT variants ? (unit->>'variant_id') OR seen ? (unit->>'variant_id') OR jsonb_typeof(unit->'amounts_minor') IS DISTINCT FROM 'array' THEN RETURN NULL; END IF;
            IF jsonb_array_length(unit->'amounts_minor') IS DISTINCT FROM (variants #>> ARRAY[unit->>'variant_id','quantity'])::integer
                OR EXISTS (SELECT 1 FROM jsonb_array_elements(unit->'amounts_minor') x WHERE ordering.carrier_retained_integer(x,9007199254740991) IS NULL) THEN RETURN NULL; END IF;
            seen:=seen||jsonb_build_object(unit->>'variant_id',true);
        END LOOP;
    END IF;
    SELECT count(*) INTO cases FROM ordering.return_cases WHERE order_id=p_order;
    IF cases>1000 THEN RETURN NULL; END IF;
    IF cases=0 THEN
        IF o.state_snapshot ?| ARRAY['return','returns'] THEN RETURN NULL; END IF;
    ELSE
        IF jsonb_typeof(o.state_snapshot->'returns') IS DISTINCT FROM 'array' THEN RETURN NULL; END IF;
        IF jsonb_array_length(o.state_snapshot->'returns')<>cases OR o.state_snapshot->'return' IS DISTINCT FROM o.state_snapshot #> ARRAY['returns',(cases-1)::text]
            OR (SELECT count(DISTINCT x->>'id') FROM jsonb_array_elements(o.state_snapshot->'returns') x)<>cases THEN RETURN NULL; END IF;
    END IF;
    FOR r IN SELECT x.*,c.completed_at,c.lease_until,c.lease_token FROM ordering.return_cases x
        LEFT JOIN ordering.return_compensations c ON (c.return_id,c.order_id,c.tenant_id,c.country,c.customer_identity_id)
            =(x.id,p_order,p_tenant,p_country::char(2),p_customer)
        WHERE x.order_id=p_order ORDER BY x.source_sequence NULLS FIRST,x.id LIMIT 1001 LOOP
        IF r.source_sequence IS NULL OR active OR r.status NOT IN ('RETURN_REQUESTED','RETURN_APPROVED','RETURNED','RETURN_REJECTED','REFUNDED')
            OR jsonb_typeof(r.lines) IS DISTINCT FROM 'array' OR r.currency<>'INR'
            OR NOT (isfinite(r.created_at) AND isfinite(r.updated_at) AND r.created_at>=o.created_at AND r.updated_at BETWEEN r.created_at AND cutoff)
        THEN RETURN NULL; END IF;
        IF jsonb_array_length(r.lines) NOT BETWEEN 1 AND 250 THEN RETURN NULL; END IF;
        SELECT x INTO STRICT copy FROM jsonb_array_elements(o.state_snapshot->'returns') x WHERE x->>'id'=r.id::text;
        IF copy->>'status' IS DISTINCT FROM r.status OR copy->'lines' IS DISTINCT FROM r.lines OR copy->>'reason' IS DISTINCT FROM r.reason
            OR copy->'refund_amount' IS DISTINCT FROM jsonb_build_object('amount_minor',r.refund_amount_minor,'currency','INR')
            OR COALESCE(copy->>'refund_reference','') IS DISTINCT FROM COALESCE(r.refund_reference,'')
            OR ordering.carrier_retained_receipt_time(copy->>'created_at') IS DISTINCT FROM r.created_at
            OR ordering.carrier_retained_receipt_time(copy->>'updated_at') IS DISTINCT FROM r.updated_at
        THEN RETURN NULL; END IF;
        gross:=0; returned_points:=0; returned_cash:=0; seen:='{}';
        FOR item IN SELECT x FROM jsonb_array_elements(r.lines) x LOOP
            IF NOT variants ? (item->>'variant_id') OR seen ? (item->>'variant_id') THEN RETURN NULL; END IF;
            line:=variants->(item->>'variant_id');
            SELECT s.* INTO part FROM ordering.shipments s WHERE s.order_id=p_order AND s.vendor_identity_id::text=line->>'vendor_id';
            IF NOT FOUND OR part.id=p_shipment OR part.status NOT IN ('DELIVERED_PENDING_CONFIRMATION','COMPLETED') THEN RETURN NULL; END IF;
            seen:=seen||jsonb_build_object(item->>'variant_id',true);
            quantity:=ordering.carrier_retained_integer(item->'quantity',10000);
            previous:=COALESCE((prior->>(item->>'variant_id'))::numeric,0);
            bought:=(line->>'quantity')::numeric;
            IF quantity IS NULL OR quantity<1 OR previous+quantity>bought THEN RETURN NULL; END IF;
            price:=ordering.saved_address_shipment_minor(line->'unit_price','INR');
            discount:=(line->>'discount_minor')::numeric; tax:=(line->>'tax_minor')::numeric;
            delta:=price*quantity-floor(discount*(previous+quantity)/bought)+floor(discount*previous/bought);
            IF o.checkout_snapshot->>'product_tax_treatment'='EXCLUSIVE' THEN delta:=delta+floor(tax*(previous+quantity)/bought)-floor(tax*previous/bought); END IF;
            IF delta<0 THEN RETURN NULL; END IF;
            gross:=gross+delta;
            line_points:=COALESCE((line->>'wallet_points')::numeric,0);
            returned_points:=returned_points+floor(line_points*(previous+quantity)/bought)-floor(line_points*previous/bought);
            IF o.checkout_snapshot?'cash_tender' THEN
                SELECT x INTO STRICT unit FROM jsonb_array_elements(o.checkout_snapshot #> '{cash_tender,units}') x WHERE x->>'variant_id'=item->>'variant_id';
                SELECT COALESCE(sum(x::text::numeric),0) INTO delta FROM jsonb_array_elements(unit->'amounts_minor') WITH ORDINALITY AS u(x,n)
                    WHERE n>previous AND n<=previous+quantity;
                returned_cash:=returned_cash+delta;
            END IF;
            IF r.status='REFUNDED' THEN prior:=prior||jsonb_build_object(item->>'variant_id',previous+quantity); END IF;
        END LOOP;
        IF gross IS DISTINCT FROM r.refund_amount_minor OR gross>9007199254740991 THEN RETURN NULL; END IF;
        IF r.status='RETURN_REJECTED' THEN CONTINUE; END IF;
        IF r.status<>'REFUNDED' THEN active:=true; CONTINUE; END IF;
        IF (isfinite(r.completed_at) AND r.completed_at BETWEEN r.created_at AND cutoff) IS NOT TRUE OR r.lease_until IS NOT NULL OR r.lease_token IS NOT NULL
            OR COALESCE(r.refund_reference,'')='' THEN RETURN NULL; END IF;
        provider_minor:=gross-returned_points*point_value-returned_cash;
        IF provider_minor<0 THEN RETURN NULL; END IF;
        IF returned_points>0 THEN points:=points||jsonb_build_array(jsonb_build_object('key','return-recovery-'||r.id||'-wallet','source_reference',r.id,'points',returned_points)); END IF;
        IF returned_cash>0 THEN cash:=cash||jsonb_build_array(jsonb_build_object('key','cash-return-'||r.id,'minor',returned_cash)); END IF;
        IF provider_minor>0 THEN payments:=payments||jsonb_build_array(jsonb_build_object('key','return-'||r.id,'minor',provider_minor,'reason',r.reason)); END IF;
        total_points:=total_points+returned_points; total_cash:=total_cash+returned_cash; total_provider:=total_provider+provider_minor;
    END LOOP;
    IF total_points+ordering.carrier_retained_integer(target->'wallet_points',9007199254740991)>original_points
        OR total_cash+(CASE WHEN target?'cash_wallet_applied' THEN ordering.saved_address_shipment_minor(target->'cash_wallet_applied','INR') ELSE 0 END)>original_cash
        OR total_provider+ordering.saved_address_shipment_minor(target->'amount_due','INR')>original_provider
    THEN RETURN NULL; END IF;
    RETURN jsonb_build_object('payment',payments,'points',points,'cash',cash);
EXCEPTION WHEN lock_not_available OR no_data_found OR too_many_rows THEN RETURN NULL;
END $$;
REVOKE ALL ON FUNCTION ordering.carrier_retained_refund_terms(uuid,text,uuid,uuid,uuid,jsonb) FROM PUBLIC;
GRANT USAGE ON SCHEMA ordering TO planext4u_commerce_owner;
GRANT EXECUTE ON FUNCTION ordering.carrier_retained_refund_terms(uuid,text,uuid,uuid,uuid,jsonb) TO planext4u_commerce_owner;

ALTER TABLE ordering.carrier_delivery_acknowledgments ADD COLUMN funding_version text NOT NULL DEFAULT 'legacy-v1'
    CHECK(funding_version IN ('legacy-v1','hosted-capture-v1','checkout-tender-v1','retained-funding-v1'));

CREATE FUNCTION ordering.verify_carrier_shipment_funding(
    p_tenant uuid,p_country text,p_customer uuid,p_order uuid,p_shipment uuid,p_payment uuid,
    p_reference text,p_method text,p_amount bigint,p_currency text
) RETURNS TABLE(state text,capture_sha256 text,funding_version text)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE snapshot jsonb; proof text; retained boolean;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
        OR ('00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[p_tenant,p_customer,p_order,p_payment])) IS NOT TRUE
        OR NOT pg_try_advisory_xact_lock(hashtextextended('franchise:'||p_tenant::text||':'||p_country,0)) THEN RETURN; END IF;
    SELECT o.checkout_snapshot,(o.state_snapshot ?| ARRAY['return','returns'])
        OR EXISTS (SELECT 1 FROM ordering.return_cases r WHERE r.order_id=o.id)
        OR EXISTS (SELECT 1 FROM ordering.shipments s WHERE s.order_id=o.id AND s.status='REJECTED')
        INTO snapshot,retained FROM ordering.orders o
        WHERE (o.id,o.tenant_id,o.country,o.customer_identity_id)=(p_order,p_tenant,p_country::char(2),p_customer) FOR UPDATE NOWAIT;
    IF NOT FOUND OR (snapshot->>'payment_id'=p_payment::text AND snapshot->>'payment_method'=p_method
        AND snapshot->>'checkout_reference'=p_reference AND ordering.saved_address_shipment_minor(snapshot->'total',p_currency)=p_amount
        AND p_currency=CASE p_country WHEN 'IN' THEN 'INR' WHEN 'NG' THEN 'NGN' END) IS NOT TRUE THEN RETURN; END IF;
    IF NOT retained THEN
        RETURN QUERY SELECT * FROM ordering.verify_carrier_product_funding(p_tenant,p_country,p_customer,p_order,p_payment,p_reference,p_method,p_amount,p_currency);
        RETURN;
    END IF;
    IF p_shipment IS NULL OR NOT ordering.carrier_retained_funding_ready() THEN RETURN; END IF;
    proof:=commerce.verify_carrier_checkout_retained_funding(p_tenant,p_country,p_customer,p_order,snapshot,p_shipment);
    IF proof IS NOT NULL THEN RETURN QUERY SELECT 'CAPTURED'::text,proof,'retained-funding-v1'::text; END IF;
EXCEPTION WHEN lock_not_available THEN RETURN;
END $$;
REVOKE ALL ON FUNCTION ordering.verify_carrier_shipment_funding(uuid,text,uuid,uuid,uuid,uuid,text,text,bigint,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION ordering.verify_carrier_shipment_funding(uuid,text,uuid,uuid,uuid,uuid,text,text,bigint,text) TO planext4u_fulfillment_owner;

CREATE OR REPLACE FUNCTION ordering.verify_carrier_product_custody(
    p_tenant uuid,p_country text,p_customer uuid,p_vendor uuid,p_order uuid,p_shipment uuid,
    p_revision bigint,p_authority text,p_generation uuid,p_consignment text
) RETURNS TABLE(payment_id uuid,method text,currency text,total_minor bigint,checkout_reference text,approval_sha256 text)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    approved ordering.carrier_product_custody_authorizations%ROWTYPE;
    original ordering.orders%ROWTYPE;
    shipment ordering.shipments%ROWTYPE;
    snapshot jsonb;
    source_currency text;
    source_minor numeric;
    source_payment text;
    source_method text;
    source_reference text;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
        OR (p_country IN ('IN','NG')) IS NOT TRUE
        OR ('00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[p_tenant,p_customer,p_vendor,p_order,p_generation])) IS NOT TRUE
        OR p_shipment IS NOT DISTINCT FROM '00000000-0000-0000-0000-000000000000'::uuid
        OR (p_revision BETWEEN 1 AND 9007199254740991) IS NOT TRUE
        OR (p_authority ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$' AND p_consignment ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$') IS NOT TRUE
        OR NOT pg_try_advisory_xact_lock(hashtextextended('franchise:'||p_tenant::text||':'||p_country,0))
    THEN RETURN; END IF;

    SELECT a.* INTO approved FROM ordering.carrier_product_custody_authorizations a
    WHERE (a.tenant_id,a.country,a.customer_identity_id,a.vendor_identity_id,a.order_id,a.ordering_revision,a.authority_id,a.generation_id,a.consignment_reference)
        =(p_tenant,p_country,p_customer,p_vendor,p_order,p_revision,p_authority,p_generation,p_consignment)
        AND a.shipment_id IS NOT DISTINCT FROM p_shipment AND a.approved_at<=clock_timestamp() AND a.expires_at>clock_timestamp();
    IF NOT FOUND THEN RETURN; END IF;
    SELECT o.* INTO original FROM ordering.orders o WHERE (o.id,o.tenant_id,o.country,o.customer_identity_id)=(p_order,p_tenant,p_country::char(2),p_customer)
        FOR UPDATE NOWAIT;
    IF NOT FOUND THEN RETURN; END IF;
    snapshot:=original.checkout_snapshot;
    source_currency:=CASE p_country WHEN 'IN' THEN 'INR' ELSE 'NGN' END;
    source_method:=snapshot->>'payment_method';
    source_minor:=ordering.saved_address_shipment_minor(snapshot->'total',source_currency);
    source_payment:=snapshot->>'payment_id';
    source_reference:=snapshot->>'checkout_reference';
    IF (original.status IN ('PLACED','ACCEPTED','PACKING','READY_FOR_HANDOVER')
        AND original.state_snapshot->>'id'=p_order::text AND original.state_snapshot->>'status'=original.status
        AND original.state_snapshot->'revision'=to_jsonb(original.revision) AND original.state_snapshot->'snapshot'=snapshot
        AND NOT original.state_snapshot?'proof'
        AND (p_shipment IS NOT NULL OR NOT (original.state_snapshot ?| ARRAY['return','returns']))
        AND (NOT snapshot?'fulfillment_mode' OR snapshot->>'fulfillment_mode'='STANDARD')
        AND NOT snapshot?'qcommerce_route'
        AND ordering.saved_address_shipment_minor(snapshot->'wallet_applied',source_currency) BETWEEN 0 AND 9007199254740991
        AND ((source_minor=0 AND source_method='WALLET') OR (source_minor BETWEEN 1 AND 9007199254740991
            AND source_method=CASE p_country WHEN 'IN' THEN 'RAZORPAY' ELSE 'PAYSTACK' END))
        AND source_payment ~ '^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$'
        AND source_payment<>'00000000-0000-0000-0000-000000000000'
        AND source_reference ~ '^checkout-[a-f0-9]{16}$'
        AND jsonb_typeof(snapshot->'lines')='array') IS NOT TRUE THEN RETURN; END IF;
    IF jsonb_array_length(snapshot->'lines') NOT BETWEEN 1 AND 250 THEN RETURN; END IF;

    IF p_shipment IS NULL THEN
        IF original.status<>'READY_FOR_HANDOVER' OR original.revision<>p_revision OR original.state_snapshot?'shipments'
            OR EXISTS (SELECT 1 FROM ordering.shipments s WHERE s.order_id=p_order)
            OR EXISTS (SELECT 1 FROM jsonb_array_elements(snapshot->'lines') AS line WHERE line->>'vendor_id' IS DISTINCT FROM p_vendor::text)
        THEN RETURN; END IF;
    ELSE
        SELECT s.* INTO shipment FROM ordering.shipments s WHERE
            (s.id,s.order_id,s.tenant_id,s.country,s.customer_identity_id,s.vendor_identity_id,s.status,s.revision)
            =(p_shipment,p_order,p_tenant,p_country::char(2),p_customer,p_vendor,'READY_FOR_HANDOVER',p_revision)
            FOR UPDATE NOWAIT;
        IF NOT FOUND OR jsonb_typeof(original.state_snapshot->'shipments') IS DISTINCT FROM 'array' THEN RETURN; END IF;
        IF jsonb_array_length(original.state_snapshot->'shipments') NOT BETWEEN 2 AND 250 THEN RETURN; END IF;
        IF (shipment.state_snapshot->>'id'=p_shipment::text AND shipment.state_snapshot->>'vendor_id'=p_vendor::text
            AND shipment.state_snapshot->>'status'='READY_FOR_HANDOVER' AND shipment.state_snapshot->'revision'=to_jsonb(p_revision)
            AND NOT (shipment.state_snapshot ?| ARRAY['proof','refund_state'])
            AND shipment.state_snapshot->'lines'=(SELECT jsonb_agg(line ORDER BY ordinal)
                FROM jsonb_array_elements(snapshot->'lines') WITH ORDINALITY AS owned(line,ordinal) WHERE line->>'vendor_id'=p_vendor::text)
            AND (SELECT count(*)=1 FROM jsonb_array_elements(original.state_snapshot->'shipments') AS part WHERE part=shipment.state_snapshot))
            IS NOT TRUE THEN RETURN; END IF;
    END IF;

    RETURN QUERY SELECT source_payment::uuid,source_method,source_currency,source_minor::bigint,source_reference,
        encode(sha256(convert_to(jsonb_build_array('carrier-product-ordering-authorization-v1',approved.id,p_tenant,p_country,p_customer,p_vendor,
            p_order,p_shipment,p_revision,p_authority,p_generation,p_consignment,approved.approved_by,approved.attestation_sha256,
            extract(epoch FROM approved.approved_at),extract(epoch FROM approved.expires_at),snapshot,shipment.state_snapshot)::text,'UTF8')),'hex');
EXCEPTION WHEN lock_not_available THEN RETURN;
END $$;

CREATE OR REPLACE FUNCTION ordering.guard_carrier_consignment_evidence_reservation() RETURNS trigger
LANGUAGE plpgsql SET search_path=pg_catalog AS $$
DECLARE
    source ordering.orders%ROWTYPE;
    part ordering.shipments%ROWTYPE;
    snapshot jsonb;
    currency text;
    method text;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' THEN
        RAISE check_violation USING MESSAGE='carrier evidence reservation requires current source rows';
    END IF;
    SELECT o.* INTO source FROM ordering.orders o WHERE (o.id,o.tenant_id,o.country,o.customer_identity_id)
        =(NEW.order_id,NEW.tenant_id,NEW.country::char(2),NEW.customer_identity_id) FOR UPDATE NOWAIT;
    IF NOT FOUND THEN RAISE check_violation USING MESSAGE='carrier evidence order scope does not match'; END IF;
    snapshot:=source.checkout_snapshot;
    currency:=CASE NEW.country WHEN 'IN' THEN 'INR' WHEN 'NG' THEN 'NGN' END;
    method:=snapshot->>'payment_method';
    IF (source.status IN ('PLACED','ACCEPTED','PACKING','READY_FOR_HANDOVER')
        AND source.state_snapshot->>'id'=NEW.order_id::text AND source.state_snapshot->>'status'=source.status
        AND source.state_snapshot->'revision'=to_jsonb(source.revision) AND source.state_snapshot->'snapshot'=snapshot
        AND NOT source.state_snapshot?'proof'
        AND (NEW.shipment_id IS NOT NULL OR NOT (source.state_snapshot ?| ARRAY['return','returns']))
        AND (NOT snapshot?'fulfillment_mode' OR snapshot->>'fulfillment_mode'='STANDARD')
        AND NOT snapshot?'qcommerce_route'
        AND ordering.saved_address_shipment_minor(snapshot->'wallet_applied',currency) BETWEEN 0 AND 9007199254740991
        AND ((ordering.saved_address_shipment_minor(snapshot->'total',currency)=0 AND method='WALLET')
            OR (ordering.saved_address_shipment_minor(snapshot->'total',currency) BETWEEN 1 AND 9007199254740991
                AND method=CASE NEW.country WHEN 'IN' THEN 'RAZORPAY' WHEN 'NG' THEN 'PAYSTACK' END))
        AND snapshot->>'payment_id' ~ '^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$'
        AND snapshot->>'payment_id'<>'00000000-0000-0000-0000-000000000000'
        AND snapshot->>'checkout_reference' ~ '^checkout-[a-f0-9]{16}$'
        AND jsonb_typeof(snapshot->'lines')='array') IS NOT TRUE
    THEN RAISE check_violation USING MESSAGE='carrier evidence requires a standard funded checkout source'; END IF;
    IF jsonb_array_length(snapshot->'lines') NOT BETWEEN 1 AND 250 THEN
        RAISE check_violation USING MESSAGE='carrier evidence checkout source is out of bounds';
    END IF;

    IF NEW.shipment_id IS NULL THEN
        IF source.status<>'READY_FOR_HANDOVER' OR source.revision<>NEW.ordering_revision OR source.state_snapshot?'shipments'
            OR EXISTS (SELECT 1 FROM ordering.shipments s WHERE s.order_id=NEW.order_id)
            OR EXISTS (SELECT 1 FROM jsonb_array_elements(snapshot->'lines') l WHERE l->>'vendor_id' IS DISTINCT FROM NEW.vendor_identity_id::text)
        THEN RAISE check_violation USING MESSAGE='carrier evidence does not identify the current merchant order'; END IF;
    ELSE
        SELECT s.* INTO part FROM ordering.shipments s WHERE
            (s.id,s.order_id,s.tenant_id,s.country,s.customer_identity_id,s.vendor_identity_id,s.revision,s.status)
            =(NEW.shipment_id,NEW.order_id,NEW.tenant_id,NEW.country::char(2),NEW.customer_identity_id,
              NEW.vendor_identity_id,NEW.ordering_revision,'READY_FOR_HANDOVER') FOR UPDATE NOWAIT;
        IF NOT FOUND OR jsonb_typeof(source.state_snapshot->'shipments') IS DISTINCT FROM 'array' THEN
            RAISE check_violation USING MESSAGE='carrier evidence does not identify the current merchant shipment';
        END IF;
        IF (jsonb_array_length(source.state_snapshot->'shipments') BETWEEN 2 AND 250
            AND part.state_snapshot->>'id'=NEW.shipment_id::text AND part.state_snapshot->>'vendor_id'=NEW.vendor_identity_id::text
            AND part.state_snapshot->>'status'='READY_FOR_HANDOVER' AND part.state_snapshot->'revision'=to_jsonb(NEW.ordering_revision)
            AND NOT (part.state_snapshot ?| ARRAY['proof','refund_state'])
            AND part.state_snapshot->'lines'=(SELECT jsonb_agg(line ORDER BY ordinal)
                FROM jsonb_array_elements(snapshot->'lines') WITH ORDINALITY AS owned(line,ordinal)
                WHERE line->>'vendor_id'=NEW.vendor_identity_id::text)
            AND (SELECT count(*)=1 FROM jsonb_array_elements(source.state_snapshot->'shipments') e WHERE e=part.state_snapshot)) IS NOT TRUE
        THEN RAISE check_violation USING MESSAGE='carrier evidence shipment snapshot does not match'; END IF;
    END IF;
    NEW.id:=gen_random_uuid();
    NEW.reserved_at:=clock_timestamp();
    RETURN NEW;
END $$;

CREATE OR REPLACE FUNCTION ordering.issue_current_carrier_consignment(
    p_tenant uuid,p_country text,p_order uuid,p_change text,p_requester uuid,p_approver uuid
) RETURNS uuid LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    terms jsonb;
    customer uuid;
    vendor uuid;
    shipment uuid;
    revision bigint;
    authority text;
    generation uuid;
    consignment text;
    provider_record text;
    verification_key text;
    observation record;
    source record;
    reserved uuid;
    approval uuid;
    approved_at timestamptz;
BEGIN
    terms:=admin.current_carrier_consignment_decision(p_tenant,p_country,p_order,p_change,p_requester,p_approver);
    IF terms IS NULL THEN
        RAISE insufficient_privilege USING MESSAGE='current independent carrier decision is required';
    END IF;
    customer:=(terms->>'customer_id')::uuid;
    vendor:=(terms->>'vendor_id')::uuid;
    shipment:=NULLIF(terms->>'shipment_id','')::uuid;
    revision:=(terms->>'ordering_revision')::bigint;
    authority:=terms->>'authority_id';
    generation:=(terms->>'generation_id')::uuid;
    consignment:=terms->>'consignment_reference';
    provider_record:=terms->>'provider_record_sha256';
    verification_key:=terms->>'verification_key_sha256';

    IF NOT supply.lock_approved_carrier_vendor(p_tenant,p_country,vendor) THEN
        RAISE no_data_found USING MESSAGE='current carrier vendor authority is required';
    END IF;
    SELECT o.* INTO observation FROM ordering.lock_verified_carrier_consignment_observation(NULL,p_tenant,p_country,
        customer,vendor,p_order,shipment,revision,authority,generation,consignment,provider_record,verification_key) o;
    IF NOT FOUND THEN
        RAISE no_data_found USING MESSAGE='current verified carrier observation is required';
    END IF;
    IF NOT pg_try_advisory_xact_lock(hashtextextended('franchise:'||p_tenant::text||':'||p_country,0)) THEN
        RAISE serialization_failure USING MESSAGE='carrier order source is busy';
    END IF;

    INSERT INTO ordering.carrier_consignment_evidence_reservations(tenant_id,country,customer_identity_id,vendor_identity_id,
        order_id,shipment_id,ordering_revision,authority_id,generation_id,consignment_reference,evidence_reference,
        provider_record_sha256,attestation_sha256,verification_key_sha256,issued_at,expires_at,verified_observation_id)
    VALUES(p_tenant,p_country,customer,vendor,p_order,shipment,revision,authority,generation,consignment,
        observation.evidence_reference,provider_record,observation.attestation_sha256,verification_key,
        observation.issued_at,observation.expires_at,observation.observation_id)
    RETURNING id INTO reserved;
    approval:=gen_random_uuid();
    approved_at:=clock_timestamp();
    IF approved_at>=observation.expires_at THEN
        RAISE no_data_found USING MESSAGE='carrier observation expired before approval';
    END IF;
    INSERT INTO ordering.carrier_product_custody_authorizations(id,tenant_id,country,customer_identity_id,vendor_identity_id,
        order_id,shipment_id,ordering_revision,authority_id,generation_id,consignment_reference,approved_by,attestation_sha256,approved_at,expires_at)
    VALUES(approval,p_tenant,p_country,customer,vendor,p_order,shipment,revision,authority,generation,consignment,p_approver,
        observation.attestation_sha256,approved_at,observation.expires_at);
    INSERT INTO ordering.carrier_consignment_governance_receipts(change_id,reservation_id,approval_id,requested_by,approved_by)
    VALUES(p_change,reserved,approval,p_requester,p_approver);

    SELECT p.* INTO source FROM ordering.lock_verified_carrier_binding_source(p_tenant,p_country,customer,vendor,p_order,shipment,
        revision,authority,generation,consignment) p WHERE p.approval_id=approval;
    IF NOT FOUND THEN
        RAISE no_data_found USING MESSAGE='exact current carrier checkout source is required';
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM ordering.verify_carrier_shipment_funding(p_tenant,p_country,customer,p_order,shipment,source.payment_id,
            source.checkout_reference,source.method,source.total_minor,source.currency)
    ) THEN
        RAISE no_data_found USING MESSAGE='exact settled carrier checkout funding is required';
    END IF;
    RETURN approval;
END $$;

CREATE OR REPLACE FUNCTION ordering.prepare_carrier_delivery_ack(
    p_tenant uuid,p_country text,p_customer uuid,p_vendor uuid,p_order uuid,p_shipment uuid,p_binding uuid,p_event text,p_revision bigint
) RETURNS TABLE(authority_id text,generation_id uuid,order_revision bigint,source_revision bigint,acknowledged_at timestamptz,replayed boolean)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    prior ordering.carrier_delivery_acknowledgments%ROWTYPE;
    o ordering.orders%ROWTYPE;
    s ordering.shipments%ROWTYPE;
    ready_state jsonb;
    witness record;
    captured record;
    expected_status text:='DELIVERED_PENDING_CONFIRMATION';
    stamp timestamptz;
    ranks text[]:=ARRAY['PENDING_PAYMENT','PLACED','ACCEPTED','PACKING','READY_FOR_HANDOVER','ASSIGNED','PICKED_UP',
        'OUT_FOR_DELIVERY','DELIVERED_PENDING_CONFIRMATION','COMPLETED'];
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('carrier-checkout-funding-cohort-v1',0))
        OR (p_country IN ('IN','NG') AND p_revision BETWEEN 1 AND 9007199254740990
            AND p_event ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$') IS NOT TRUE
        OR ('00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[p_tenant,p_customer,p_vendor,p_order,p_binding])) IS NOT TRUE
        OR p_shipment IS NOT DISTINCT FROM '00000000-0000-0000-0000-000000000000'::uuid
    THEN RETURN; END IF;
    IF NOT pg_try_advisory_xact_lock(hashtextextended('franchise:'||p_tenant::text||':'||p_country,0)) THEN
        RAISE SQLSTATE '40001' USING MESSAGE='carrier ordering is busy';
    END IF;
    SELECT a.* INTO prior FROM ordering.carrier_delivery_acknowledgments a WHERE a.binding_id=p_binding;
    IF FOUND THEN
        IF (prior.tenant_id,prior.country,prior.customer_identity_id,prior.vendor_identity_id,prior.order_id,prior.event_id,prior.original_revision)
                =(p_tenant,p_country,p_customer,p_vendor,p_order,p_event,p_revision)
            AND prior.shipment_id IS NOT DISTINCT FROM p_shipment
            AND fulfillment.carrier_product_generation_active(p_tenant,p_country,prior.authority_id,prior.generation_id)
        THEN RETURN QUERY SELECT prior.authority_id,prior.generation_id,prior.resulting_order_revision,
            prior.original_revision+1,prior.acknowledged_at,true; END IF;
        RETURN;
    END IF;
    SELECT e.* INTO witness FROM fulfillment.read_verified_carrier_product_delivery(
        p_tenant,p_country,p_customer,p_vendor,p_order,p_shipment,p_binding,p_event) e;
    IF NOT FOUND OR witness.ordering_revision<>p_revision THEN RETURN; END IF;
    IF NOT EXISTS (SELECT 1 FROM ordering.carrier_product_custody_authorizations a WHERE
        (a.id,a.tenant_id,a.country,a.customer_identity_id,a.vendor_identity_id,a.order_id,a.ordering_revision,
        a.authority_id,a.generation_id,a.consignment_reference)
        =(witness.approval_id,p_tenant,p_country,p_customer,p_vendor,p_order,p_revision,witness.authority_id,
          witness.generation_id,witness.consignment_reference)
        AND a.shipment_id IS NOT DISTINCT FROM p_shipment AND a.approved_at<=witness.bound_at AND a.expires_at>witness.bound_at)
    THEN RETURN; END IF;

    SELECT x.* INTO o FROM ordering.orders x WHERE (x.id,x.tenant_id,x.country,x.customer_identity_id)
        =(p_order,p_tenant,p_country::char(2),p_customer) FOR UPDATE NOWAIT;
    IF NOT FOUND OR o.revision NOT BETWEEN 1 AND 9007199254740990 OR o.state_snapshot?'proof'
        OR (p_shipment IS NULL AND o.state_snapshot ?| ARRAY['return','returns'])
    THEN RETURN; END IF;
    IF p_shipment IS NULL THEN
        IF o.status<>'READY_FOR_HANDOVER' OR o.revision<>p_revision OR o.state_snapshot?'shipments'
            OR EXISTS (SELECT 1 FROM ordering.shipments x WHERE x.order_id=p_order)
        THEN RETURN; END IF;
        ready_state:=o.state_snapshot;
    ELSE
        SELECT x.* INTO s FROM ordering.shipments x WHERE
            (x.id,x.order_id,x.tenant_id,x.country,x.customer_identity_id,x.vendor_identity_id,x.revision,x.status)
            =(p_shipment,p_order,p_tenant,p_country::char(2),p_customer,p_vendor,p_revision,'READY_FOR_HANDOVER') FOR UPDATE NOWAIT;
        IF NOT FOUND OR jsonb_typeof(o.state_snapshot->'shipments') IS DISTINCT FROM 'array' THEN RETURN; END IF;
        IF jsonb_array_length(o.state_snapshot->'shipments') NOT BETWEEN 2 AND 250
            OR (SELECT count(*) FROM jsonb_array_elements(o.state_snapshot->'shipments') x WHERE x=s.state_snapshot)<>1
            OR EXISTS (SELECT 1 FROM ordering.shipments x WHERE x.order_id=p_order AND
                (x.status<>ALL(ranks||ARRAY['REJECTED','CANCELLED']) OR
                 (x.tenant_id,x.country,x.customer_identity_id)<>(p_tenant,p_country::char(2),p_customer)))
        THEN RETURN; END IF;
        SELECT ranks[min(array_position(ranks,CASE WHEN x.id=p_shipment THEN 'DELIVERED_PENDING_CONFIRMATION' ELSE x.status END))]
            INTO expected_status FROM ordering.shipments x WHERE x.order_id=p_order;
        ready_state:=s.state_snapshot;
    END IF;
    IF ordering.carrier_ready_state_sha256(o.checkout_snapshot,ready_state)<>witness.ready_state_sha256
        OR jsonb_typeof(ready_state->'timeline') IS DISTINCT FROM 'array' THEN RETURN; END IF;
    SELECT c.* INTO captured FROM ordering.verify_carrier_shipment_funding(p_tenant,p_country,p_customer,p_order,p_shipment,witness.payment_id,
        witness.checkout_reference,witness.payment_method,witness.captured_minor,witness.currency) c;
    IF NOT FOUND OR captured.capture_sha256<>witness.capture_sha256 THEN RETURN; END IF;
    stamp:=clock_timestamp();
    IF stamp<witness.attested_at OR stamp<witness.occurred_at OR stamp<o.updated_at
        OR (p_shipment IS NOT NULL AND stamp<s.updated_at)
    THEN RETURN; END IF;

    INSERT INTO ordering.carrier_delivery_acknowledgments(binding_id,tenant_id,country,customer_identity_id,vendor_identity_id,
        order_id,shipment_id,authority_id,generation_id,approval_id,event_id,authorization_sha256,body_sha256,proof_sha256,
        original_revision,resulting_order_revision,resulting_order_status,checkout_sha256,timeline_sha256,sibling_state_sha256,
        occurred_at,acknowledged_at,funding_version)
        VALUES(p_binding,p_tenant,p_country,p_customer,p_vendor,p_order,p_shipment,witness.authority_id,witness.generation_id,
            witness.approval_id,p_event,witness.authorization_sha256,witness.body_sha256,witness.proof_sha256,p_revision,o.revision+1,
            expected_status,ordering.carrier_ack_json_sha256(o.checkout_snapshot),ordering.carrier_ack_json_sha256(ready_state->'timeline'),
            ordering.carrier_ack_siblings_sha256(p_order,p_shipment),witness.occurred_at,stamp,captured.funding_version);
    RETURN QUERY SELECT witness.authority_id,witness.generation_id,o.revision+1,p_revision+1,stamp,false;
END $$;

CREATE OR REPLACE FUNCTION ordering.read_vendor_carrier_handoff(
    p_tenant uuid,p_country text,p_vendor uuid,p_order uuid,p_shipment uuid,p_revision bigint
) RETURNS TABLE(approval_id uuid,expires_at timestamptz,binding_id uuid,bound_at timestamptz,authority_id text,generation_id uuid)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    approved ordering.carrier_product_custody_authorizations%ROWTYPE;
    bound record;
    source record;
BEGIN
    IF NOT supply.lock_approved_carrier_vendor(p_tenant,p_country,p_vendor) THEN RETURN; END IF;
    SELECT a.* INTO approved
    FROM ordering.carrier_product_custody_authorizations a
    JOIN ordering.carrier_consignment_governance_receipts g ON g.approval_id=a.id
    JOIN ordering.carrier_consignment_evidence_reservations r ON r.id=g.reservation_id
    JOIN ordering.carrier_consignment_verified_observations v ON v.id=r.verified_observation_id
    WHERE (a.tenant_id,a.country,a.vendor_identity_id,a.order_id,a.ordering_revision)=(p_tenant,p_country,p_vendor,p_order,p_revision)
      AND a.shipment_id IS NOT DISTINCT FROM p_shipment;
    IF NOT FOUND THEN RETURN; END IF;
    IF NOT fulfillment.carrier_product_generation_active(p_tenant,p_country,approved.authority_id,approved.generation_id)
    THEN RETURN; END IF;
    SELECT b.* INTO bound FROM fulfillment.read_vendor_carrier_binding(p_tenant,p_country,p_vendor,p_order,p_shipment,p_revision,approved.id) b;
    IF FOUND THEN
        RETURN QUERY SELECT approved.id,approved.expires_at,bound.binding_id,bound.bound_at,approved.authority_id,approved.generation_id;
        RETURN;
    END IF;
    SELECT p.* INTO source FROM ordering.lock_verified_carrier_binding_source(p_tenant,p_country,approved.customer_identity_id,p_vendor,p_order,
        p_shipment,p_revision,approved.authority_id,approved.generation_id,approved.consignment_reference) p WHERE p.approval_id=approved.id;
    IF NOT FOUND THEN RETURN; END IF;
    IF NOT EXISTS (SELECT 1 FROM ordering.verify_carrier_shipment_funding(p_tenant,p_country,approved.customer_identity_id,p_order,p_shipment,
        source.payment_id,source.checkout_reference,source.method,source.total_minor,source.currency)) THEN RETURN; END IF;
    RETURN QUERY SELECT approved.id,approved.expires_at,NULL::uuid,NULL::timestamptz,approved.authority_id,approved.generation_id;
EXCEPTION WHEN lock_not_available OR serialization_failure THEN
    RAISE serialization_failure USING MESSAGE='carrier handoff source is busy';
END $$;

CREATE FUNCTION ordering.carrier_retained_funding_ready() RETURNS boolean
LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    RETURN COALESCE(has_function_privilege(to_regprocedure('commerce.verify_carrier_checkout_retained_funding(uuid,text,uuid,uuid,jsonb,uuid)'),'EXECUTE')
        AND has_function_privilege(to_regprocedure('commerce.carrier_retained_funding_ready()'),'EXECUTE')
        AND has_function_privilege(to_regprocedure('fulfillment.carrier_retained_funding_installed()'),'EXECUTE')
        AND fulfillment.carrier_retained_funding_installed() AND commerce.carrier_retained_funding_ready()
        AND (SELECT count(*)=2 FROM pg_trigger WHERE tgrelid IN ('ordering.shipments'::regclass,'ordering.shipment_rejection_compensations'::regclass)
            AND tgname='a_carrier_retained_source_scope' AND tgenabled='A' AND NOT tgisinternal
            AND tgfoid=to_regprocedure('ordering.lock_carrier_retained_shipment_scope()')),false);
EXCEPTION WHEN undefined_function OR insufficient_privilege THEN RETURN false;
END $$;
REVOKE ALL ON FUNCTION ordering.carrier_retained_funding_ready() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION ordering.carrier_retained_funding_ready() TO planext4u_fulfillment_owner,planext4u_admin_runtime;
CREATE FUNCTION ordering.carrier_retained_ack_used() RETURNS boolean
LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT EXISTS(SELECT 1 FROM ordering.carrier_delivery_acknowledgments WHERE funding_version='retained-funding-v1')
$$;
REVOKE ALL ON FUNCTION ordering.carrier_retained_ack_used() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION ordering.carrier_retained_ack_used() TO planext4u_fulfillment_owner;
CREATE OR REPLACE FUNCTION ordering.carrier_checkout_funding_ready() RETURNS boolean
LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    RETURN COALESCE(has_function_privilege(to_regprocedure('commerce.verify_carrier_checkout_funding(uuid,text,uuid,uuid,jsonb)'),'EXECUTE')
        AND commerce.carrier_checkout_funding_ready() AND ordering.carrier_retained_funding_ready(),false);
EXCEPTION WHEN undefined_function OR insufficient_privilege THEN RETURN false;
END $$;

RESET ROLE;
