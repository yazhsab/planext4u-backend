SET ROLE planext4u_ordering_owner;

-- The original checkout assigns the largest remainders by canonical index.
-- Use exact integer quotient and remainder at every intermediate.
CREATE FUNCTION ordering.saved_address_cash_shipment_allocate(p_amount numeric,p_weights numeric[])
RETURNS numeric[] LANGUAGE sql IMMUTABLE SET search_path=pg_catalog AS $$
    WITH weights AS (
        SELECT value,ordinal,sum(value) OVER () AS total,count(*) OVER () AS size
        FROM unnest(p_weights) WITH ORDINALITY AS input(value,ordinal)
    ), parts AS (
        SELECT ordinal,div(p_amount*CASE WHEN total=0 THEN 1 ELSE value END,CASE WHEN total=0 THEN size ELSE total END) AS base,
            mod(p_amount*CASE WHEN total=0 THEN 1 ELSE value END,CASE WHEN total=0 THEN size ELSE total END) AS remainder
        FROM weights
    )
    SELECT array_agg(allocated ORDER BY ordinal) FROM (
        SELECT ordinal,base+CASE WHEN row_number() OVER (ORDER BY remainder DESC,ordinal)<=p_amount-sum(base) OVER ()
            THEN 1 ELSE 0 END AS allocated
        FROM parts
    ) allocations;
$$;

-- Reconstruct the purchased per-unit allocation and its vendor fees. This
-- exact version follows the standard checkout's minor-units-v1 algorithm.
CREATE FUNCTION ordering.saved_address_cash_shipment_tender(p_snapshot jsonb)
RETURNS jsonb LANGUAGE plpgsql IMMUTABLE SET search_path=pg_catalog AS $$
DECLARE
    tender jsonb:=p_snapshot->'cash_tender';
    lines jsonb:=p_snapshot->'lines';
    currency text:=p_snapshot #>> '{total,currency}';
    treatment text:=p_snapshot->>'product_tax_treatment';
    point_value numeric;
    cash numeric;
    due numeric;
    platform numeric;
    fee_tax numeric;
    delivery numeric;
BEGIN
    IF (jsonb_typeof(lines)='array' AND jsonb_typeof(tender)='object'
        AND jsonb_typeof(tender->'units')='array' AND jsonb_typeof(tender->'fees')='array'
        AND tender->>'allocation_version'='minor-units-v1'
        AND tender->>'debit_id' ~ '^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$'
        AND tender->>'debit_id'<>'00000000-0000-0000-0000-000000000000'
        AND p_snapshot->>'wallet_allocation_version'='per-unit-v1'
        AND jsonb_typeof(p_snapshot->'wallet_point_value_minor')='number'
        AND p_snapshot->>'wallet_point_value_minor' ~ '^[1-9][0-9]{0,15}$'
        AND treatment IN ('INCLUSIVE','EXCLUSIVE') AND currency IN ('INR','NGN')) IS NOT TRUE THEN RETURN NULL; END IF;
    IF (jsonb_array_length(lines) BETWEEN 1 AND 250 AND jsonb_array_length(tender->'units')=jsonb_array_length(lines)
        AND jsonb_array_length(tender->'fees') BETWEEN 1 AND 250) IS NOT TRUE THEN RETURN NULL; END IF;
    point_value:=(p_snapshot->>'wallet_point_value_minor')::numeric;
    cash:=ordering.saved_address_shipment_minor(tender->'amount',currency);
    due:=ordering.saved_address_shipment_minor(p_snapshot->'total',currency);
    platform:=ordering.saved_address_shipment_minor(p_snapshot->'platform_fee',currency);
    fee_tax:=ordering.saved_address_shipment_minor(p_snapshot->'platform_fee_tax',currency);
    delivery:=ordering.saved_address_shipment_minor(p_snapshot->'delivery_fee',currency);
    IF (cash>0 AND cash+due<=9007199254740991 AND point_value<=9007199254740991
        AND platform+fee_tax+delivery=ordering.saved_address_shipment_minor(p_snapshot->'fees',currency)) IS NOT TRUE THEN RETURN NULL; END IF;
    IF EXISTS (SELECT 1 FROM jsonb_array_elements(lines) AS line WHERE
        (line->>'variant_id' ~ '^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$'
        AND line->>'vendor_id' ~ '^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$'
        AND line->>'variant_id'<>'00000000-0000-0000-0000-000000000000'
        AND line->>'vendor_id'<>'00000000-0000-0000-0000-000000000000'
        AND jsonb_typeof(line->'quantity')='number' AND line->>'quantity' ~ '^[1-9][0-9]{0,4}$'
        AND jsonb_typeof(line->'discount_minor')='number' AND line->>'discount_minor' ~ '^(0|[1-9][0-9]{0,15})$'
        AND jsonb_typeof(line->'tax_minor')='number' AND line->>'tax_minor' ~ '^(0|[1-9][0-9]{0,15})$'
        AND (NOT line?'wallet_points' OR (jsonb_typeof(line->'wallet_points')='number'
            AND line->>'wallet_points' ~ '^(0|[1-9][0-9]{0,15})$'))
        AND ordering.saved_address_shipment_minor(line->'unit_price',currency) IS NOT NULL
        AND ordering.saved_address_shipment_minor(line->'line_total',currency) IS NOT NULL) IS NOT TRUE)
    THEN RETURN NULL; END IF;
    IF (SELECT sum((line->>'quantity')::int) FROM jsonb_array_elements(lines) AS line)>10000
        OR (SELECT count(DISTINCT line->>'variant_id') FROM jsonb_array_elements(lines) AS line)<>jsonb_array_length(lines)
    THEN RETURN NULL; END IF;

    RETURN (
        WITH input AS MATERIALIZED (
            SELECT line->>'variant_id' AS variant,line->>'vendor_id' AS vendor,(line->>'quantity')::int AS quantity,
                ordering.saved_address_shipment_minor(line->'unit_price',currency) AS price,
                ordering.saved_address_shipment_minor(line->'line_total',currency) AS line_total,
                (line->>'discount_minor')::numeric AS discount,(line->>'tax_minor')::numeric AS tax,
                COALESCE((line->>'wallet_points')::numeric,0) AS points
            FROM jsonb_array_elements(lines) AS line
        ), fact_check AS MATERIALIZED (
            SELECT count(*)>0 AND bool_and(price*quantity=line_total AND discount<=line_total
                AND tax<=9007199254740991 AND points<=9007199254740991)
                AND sum(points*point_value)=ordering.saved_address_shipment_minor(p_snapshot->'wallet_applied',currency) AS valid
            FROM input
        ), vendors AS MATERIALIZED (
            SELECT vendor,row_number() OVER (ORDER BY vendor COLLATE "C")::int AS ordinal,
                sum(line_total-discount+CASE WHEN treatment='EXCLUSIVE' THEN tax ELSE 0 END) AS gross
            FROM input GROUP BY vendor
        ), weights AS (
            SELECT array_agg(gross ORDER BY ordinal) AS values FROM vendors
        ), fee_splits AS MATERIALIZED (
            SELECT ordering.saved_address_cash_shipment_allocate(platform,values) AS platform_amount,
                ordering.saved_address_cash_shipment_allocate(fee_tax,values) AS tax_amount,
                ordering.saved_address_cash_shipment_allocate(delivery,values) AS delivery_amount
            FROM weights
        ), fee_rows AS MATERIALIZED (
            SELECT v.vendor,v.ordinal,f.platform_amount[v.ordinal] AS platform_amount,
                f.tax_amount[v.ordinal] AS tax_amount,f.delivery_amount[v.ordinal] AS delivery_amount
            FROM vendors v CROSS JOIN fee_splits f
        ), unit_rows AS MATERIALIZED (
            SELECT i.variant,i.vendor,unit,row_number() OVER (ORDER BY i.variant COLLATE "C",unit)::int AS ordinal,
                i.price-div(i.discount*unit,i.quantity)+div(i.discount*(unit-1),i.quantity)
                +CASE WHEN treatment='EXCLUSIVE' THEN div(i.tax*unit,i.quantity)-div(i.tax*(unit-1),i.quantity) ELSE 0 END
                -(div(i.points*unit,i.quantity)-div(i.points*(unit-1),i.quantity))*point_value AS budget
            FROM input i CROSS JOIN LATERAL generate_series(1,i.quantity) AS unit
        ), vector AS MATERIALIZED (
            SELECT ordinal,variant,vendor,unit,budget FROM unit_rows
            UNION ALL SELECT ordinal+(SELECT count(*) FROM unit_rows),NULL,vendor,NULL,
                platform_amount+tax_amount+delivery_amount FROM fee_rows
        ), budget AS (
            SELECT array_agg(budget ORDER BY ordinal) AS weights,
                bool_and(budget BETWEEN 0 AND 9007199254740991) AND sum(budget)=due+cash AS valid
            FROM vector
        ), allocations AS MATERIALIZED (
            SELECT CASE WHEN b.valid AND f.valid THEN ordering.saved_address_cash_shipment_allocate(cash,b.weights) END AS values
            FROM budget b CROSS JOIN fact_check f
        ), assigned AS MATERIALIZED (
            SELECT v.*,a.values[v.ordinal::int] AS allocated FROM vector v CROSS JOIN allocations a
        ), expected_units AS (
            SELECT jsonb_agg(jsonb_build_object('variant_id',variant,'amounts_minor',amounts) ORDER BY variant COLLATE "C") AS values
            FROM (SELECT variant,jsonb_agg(allocated ORDER BY unit) AS amounts
                FROM assigned WHERE variant IS NOT NULL GROUP BY variant) grouped
        ), expected_fees AS (
            SELECT jsonb_agg(jsonb_build_object('vendor_id',vendor,'amount_minor',allocated) ORDER BY vendor COLLATE "C") AS values
            FROM assigned WHERE variant IS NULL
        ), vendor_cash AS (
            SELECT vendor,sum(allocated) AS amount FROM assigned GROUP BY vendor
        ), scope AS (
            SELECT jsonb_object_agg(f.vendor,jsonb_build_object('cash',c.amount,'platform_fee',f.platform_amount,
                'platform_fee_tax',f.tax_amount,'delivery_fee',f.delivery_amount)) AS proof
            FROM fee_rows f JOIN vendor_cash c USING(vendor)
        )
        SELECT CASE WHEN (SELECT bool_and(allocated BETWEEN 0 AND budget) FROM assigned) IS TRUE
            AND tender=jsonb_build_object('amount',tender->'amount','debit_id',tender->>'debit_id',
                'allocation_version','minor-units-v1','units',u.values,'fees',f.values)
            THEN scope.proof END
        FROM expected_units u CROSS JOIN expected_fees f CROSS JOIN scope
    );
END $$;
REVOKE ALL ON FUNCTION ordering.saved_address_cash_shipment_allocate(numeric,numeric[]),
    ordering.saved_address_cash_shipment_tender(jsonb) FROM PUBLIC;

CREATE FUNCTION ordering.saved_address_standard_cash_product_shipments(o ordering.orders,p_cutoff timestamptz,p_cash_by_vendor jsonb)
RETURNS jsonb LANGUAGE plpgsql VOLATILE SET search_path=pg_catalog AS $$
DECLARE
    shipment ordering.shipments%ROWTYPE;
    expected integer;
    shipment_count integer:=0;
    vendor_count integer;
    scoped_snapshot jsonb;
    ordered_lines jsonb;
    events jsonb;
    photo text;
    ack text;
    ack_count bigint;
    currency text;
    due numeric;
    cash numeric;
    total_cash numeric:=0;
    vendor_cash jsonb;
    applied numeric;
    gross numeric;
    total_due numeric:=0;
    total_applied numeric:=0;
    points numeric;
    total_points numeric:=0;
    point_value numeric;
    delivered_at timestamptz;
    completed_at timestamptz;
    source_rows jsonb:='[]';
    evidence jsonb:='[]';
    zero_byte bytea:=decode('00','hex');
BEGIN
    IF jsonb_typeof(o.state_snapshot->'shipments') IS DISTINCT FROM 'array'
        OR jsonb_typeof(o.checkout_snapshot->'lines') IS DISTINCT FROM 'array' THEN RETURN NULL; END IF;
    expected:=jsonb_array_length(o.state_snapshot->'shipments');
    IF expected NOT BETWEEN 2 AND 250 OR jsonb_array_length(o.checkout_snapshot->'lines') NOT BETWEEN 2 AND 250
        OR o.state_snapshot?'proof' OR EXISTS (SELECT 1 FROM ordering.delivery_proofs p WHERE p.order_id=o.id)
    THEN RETURN NULL; END IF;
    SELECT count(DISTINCT l->>'vendor_id') INTO vendor_count FROM jsonb_array_elements(o.checkout_snapshot->'lines') AS l;
    IF vendor_count<>expected OR jsonb_typeof(p_cash_by_vendor) IS DISTINCT FROM 'object' THEN RETURN NULL; END IF;
    currency:=o.checkout_snapshot #>> '{total,currency}';
    IF (currency=CASE o.country WHEN 'IN' THEN 'INR' WHEN 'NG' THEN 'NGN' END) IS NOT TRUE THEN RETURN NULL; END IF;
    IF (jsonb_typeof(o.checkout_snapshot->'wallet_point_value_minor')='number'
        AND o.checkout_snapshot->>'wallet_point_value_minor' ~ '^[1-9][0-9]{0,15}$') IS TRUE
    THEN point_value:=(o.checkout_snapshot->>'wallet_point_value_minor')::numeric; END IF;

    FOR shipment IN SELECT * FROM ordering.shipments WHERE order_id=o.id ORDER BY id LIMIT 251 LOOP
        shipment_count:=shipment_count+1;
        IF shipment_count>expected OR shipment.tenant_id<>o.tenant_id OR shipment.country<>o.country
            OR shipment.customer_identity_id<>o.customer_identity_id
            OR '00000000-0000-0000-0000-000000000000'::uuid=ANY(ARRAY[shipment.id,shipment.vendor_identity_id])
            OR shipment.status<>'COMPLETED' OR shipment.revision NOT BETWEEN 9 AND 250
            OR NOT isfinite(shipment.created_at) OR NOT isfinite(shipment.updated_at)
            OR shipment.created_at<o.created_at OR shipment.updated_at>o.updated_at
            OR shipment.created_at>shipment.updated_at OR shipment.updated_at>p_cutoff
        THEN RETURN NULL; END IF;
        scoped_snapshot:=shipment.state_snapshot;
        vendor_cash:=p_cash_by_vendor->(shipment.vendor_identity_id::text);
        cash:=ordering.saved_address_shipment_minor(scoped_snapshot->'cash_wallet_applied',currency);
        IF (scoped_snapshot->>'id'=shipment.id::text AND scoped_snapshot->>'vendor_id'=shipment.vendor_identity_id::text
            AND scoped_snapshot->>'status'=shipment.status AND scoped_snapshot->'revision'=to_jsonb(shipment.revision)
            AND NOT scoped_snapshot?'refund_state'
            AND jsonb_typeof(vendor_cash)='object' AND cash=(vendor_cash->>'cash')::numeric
            AND ordering.saved_address_shipment_minor(scoped_snapshot->'platform_fee',currency)=(vendor_cash->>'platform_fee')::numeric
            AND ordering.saved_address_shipment_minor(scoped_snapshot->'platform_fee_tax',currency)=(vendor_cash->>'platform_fee_tax')::numeric
            AND ordering.saved_address_shipment_minor(scoped_snapshot->'delivery_fee',currency)=(vendor_cash->>'delivery_fee')::numeric
            AND EXISTS (SELECT 1 FROM jsonb_array_elements(o.state_snapshot->'shipments') AS current_snapshot WHERE current_snapshot=scoped_snapshot)
            AND abs(extract(epoch FROM (ordering.saved_address_shipment_time(scoped_snapshot->>'created_at')-shipment.created_at)))<=0.000001
            AND abs(extract(epoch FROM (ordering.saved_address_shipment_time(scoped_snapshot->>'updated_at')-shipment.updated_at)))<=0.000001)
            IS NOT TRUE THEN RETURN NULL; END IF;

        SELECT jsonb_agg(l ORDER BY ordinal),COALESCE(sum(CASE WHEN NOT l?'wallet_points' THEN 0
            WHEN jsonb_typeof(l->'wallet_points')='number' AND l->>'wallet_points' ~ '^(0|[1-9][0-9]{0,15})$'
            THEN (l->>'wallet_points')::numeric END),0)
        INTO ordered_lines,points
        FROM jsonb_array_elements(o.checkout_snapshot->'lines') WITH ORDINALITY AS parent_lines(l,ordinal)
        WHERE l->>'vendor_id'=shipment.vendor_identity_id::text;
        due:=ordering.saved_address_shipment_minor(scoped_snapshot->'amount_due',currency);
        applied:=ordering.saved_address_shipment_minor(scoped_snapshot->'wallet_applied',currency);
        gross:=ordering.saved_address_shipment_minor(scoped_snapshot->'total',currency);
        IF (ordered_lines IS NOT NULL AND scoped_snapshot->'lines'=ordered_lines AND scoped_snapshot->'wallet_points'=to_jsonb(points)
            AND points BETWEEN 0 AND 9007199254740991 AND gross=due+applied+cash
            AND (points=0 AND applied=0 OR points>0 AND point_value BETWEEN 1 AND 9007199254740991 AND applied=points*point_value))
            IS NOT TRUE THEN RETURN NULL; END IF;
        total_due:=total_due+due;
        total_cash:=total_cash+cash;
        total_applied:=total_applied+applied;
        total_points:=total_points+points;

        photo:=scoped_snapshot #>> '{proof,photo_asset_id}';
        events:=scoped_snapshot->'timeline';
        IF (photo ~ '^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$' AND photo<>'00000000-0000-0000-0000-000000000000'
            AND scoped_snapshot->'proof'=jsonb_build_object('policy_version','fulfillment-private-pod-v1',
                'photo_asset_id',photo,'otp_verified',false,'signed_at','0001-01-01T00:00:00Z')
            AND jsonb_typeof(events)='array') IS NOT TRUE THEN RETURN NULL; END IF;
        IF (jsonb_array_length(events)=shipment.revision
            AND events #>> '{-1,status}'='COMPLETED' AND events #>> '{-1,actor}'='CUSTOMER'
            AND events #>> '{-2,status}'='DELIVERED_PENDING_CONFIRMATION' AND events #>> '{-2,actor}'='RIDER'
            AND events #>> '{-3,status}'='OUT_FOR_DELIVERY' AND events #>> '{-3,actor}'='RIDER'
            AND events #>> '{-4,status}'='PICKED_UP' AND events #>> '{-4,actor}'='RIDER'
            AND events #>> '{-5,status}'='ASSIGNED' AND events #>> '{-5,actor}'='PLATFORM'
            AND events #>> '{-6,status}'='READY_FOR_HANDOVER' AND events #>> '{-6,actor}'='VENDOR'
            AND events #>> '{-7,status}'='PACKING' AND events #>> '{-7,actor}'='VENDOR'
            AND events #>> '{-8,status}'='ACCEPTED' AND events #>> '{-8,actor}'='VENDOR') IS NOT TRUE
        THEN RETURN NULL; END IF;
        IF EXISTS (SELECT 1 FROM (
            SELECT occurred,lag(occurred) OVER (ORDER BY ordinal) AS previous
            FROM (SELECT ordering.saved_address_shipment_time(e->>'created_at') AS occurred,ordinal
                FROM jsonb_array_elements(events) WITH ORDINALITY AS timeline(e,ordinal)) AS parsed
        ) chronology WHERE occurred IS NULL OR occurred<previous OR occurred<shipment.created_at-interval '1 microsecond'
            OR occurred>shipment.updated_at+interval '1 microsecond') THEN RETURN NULL; END IF;
        delivered_at:=ordering.saved_address_shipment_time(events #>> '{-2,created_at}');
        completed_at:=ordering.saved_address_shipment_time(events #>> '{-1,created_at}');
        IF (abs(extract(epoch FROM (completed_at-shipment.updated_at)))<=0.000001) IS NOT TRUE THEN RETURN NULL; END IF;

        -- Every outbox replay contains the whole order and can include the
        -- previously delivered siblings. Its exact original command digest
        -- identifies which shipment, revision and POD this event changed.
        SELECT count(*),min(substring(r.idempotency_key FROM
            '^delivery-sync-([a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12})-OUT_FOR_DELIVERY$'))
        INTO ack_count,ack
        FROM ordering.idempotency_records r
        WHERE r.tenant_id=o.tenant_id AND r.country=o.country AND r.customer_identity_id=o.customer_identity_id
            AND r.idempotency_key ~ '^delivery-sync-[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}-OUT_FOR_DELIVERY$'
            AND r.request_fingerprint=encode(sha256(convert_to('shipment','UTF8')||zero_byte||convert_to(o.id::text,'UTF8')||zero_byte||
                convert_to(shipment.id::text,'UTF8')||zero_byte||convert_to((shipment.revision-2)::text,'UTF8')||zero_byte||
                convert_to('DELIVERED_PENDING_CONFIRMATION','UTF8')||zero_byte||convert_to('RIDER','UTF8')||zero_byte||zero_byte||
                convert_to('&{PolicyVersion:fulfillment-private-pod-v1 PhotoAssetID:'||photo||
                    ' RecipientName: OTPVerified:false SignedAt:0001-01-01 00:00:00 +0000 UTC}','UTF8')),'hex')
            AND r.response_payload->>'id'=o.id::text AND r.response_payload->'snapshot'=o.checkout_snapshot
            AND isfinite(r.created_at) AND r.created_at BETWEEN delivered_at-interval '1 microsecond' AND shipment.updated_at
            AND CASE WHEN jsonb_typeof(r.response_payload->'shipments')='array' THEN
                CASE WHEN jsonb_array_length(r.response_payload->'shipments')=expected THEN
                    EXISTS (SELECT 1 FROM jsonb_array_elements(r.response_payload->'shipments') AS recorded
                        WHERE recorded-ARRAY['revision','status','allowed_actions','updated_at','timeline']=
                            scoped_snapshot-ARRAY['revision','status','allowed_actions','updated_at','timeline']
                          AND recorded->'revision'=to_jsonb(shipment.revision-1)
                          AND recorded->>'status'='DELIVERED_PENDING_CONFIRMATION'
                          AND recorded->'timeline'=events-(-1)) END END;
        IF ack_count<>1 OR ack IS NULL OR ack='00000000-0000-0000-0000-000000000000' THEN RETURN NULL; END IF;
        source_rows:=source_rows||jsonb_build_array(jsonb_build_object('shipment_id',shipment.id,
            'vendor_id',shipment.vendor_identity_id,'photo_id',photo,'delivery_event_id',ack));
        evidence:=evidence||jsonb_build_array(jsonb_build_array(shipment.id,scoped_snapshot,
            extract(epoch FROM shipment.created_at),extract(epoch FROM shipment.updated_at),ack));
    END LOOP;
    IF (shipment_count=expected AND total_due=ordering.saved_address_shipment_minor(o.checkout_snapshot->'total',currency)
        AND total_applied=ordering.saved_address_shipment_minor(o.checkout_snapshot->'wallet_applied',currency)
        AND total_cash=ordering.saved_address_shipment_minor(o.checkout_snapshot #> '{cash_tender,amount}',currency)) IS NOT TRUE
    THEN RETURN NULL; END IF;
    RETURN jsonb_build_object('sources',source_rows,'wallet_points',total_points,
        'sha256',encode(sha256(convert_to(evidence::text,'UTF8')),'hex'));
END $$;
REVOKE ALL ON FUNCTION ordering.saved_address_standard_cash_product_shipments(ordering.orders,timestamptz,jsonb) FROM PUBLIC;

CREATE FUNCTION ordering.saved_address_cash_shipped_product_history(p_tenant uuid,p_country text,p_subject uuid,p_cutoff timestamptz)
RETURNS jsonb LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
        OR (p_country IN ('IN','NG')) IS NOT TRUE
        OR ('00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[p_tenant,p_subject])) IS NOT TRUE
        OR (isfinite(p_cutoff) AND p_cutoff<=clock_timestamp()) IS NOT TRUE
        OR NOT pg_try_advisory_xact_lock(hashtextextended('franchise:'||p_tenant::text||':'||p_country,0))
    THEN RETURN NULL; END IF;

    RETURN (
        WITH orders AS MATERIALIZED (
            SELECT * FROM ordering.orders WHERE tenant_id=p_tenant AND country=p_country::char(2)
                AND customer_identity_id=p_subject LIMIT 251
        ), replays AS MATERIALIZED (
            SELECT * FROM ordering.idempotency_records WHERE tenant_id=p_tenant AND country=p_country::char(2)
                AND customer_identity_id=p_subject LIMIT 501
        ), checked AS (
            SELECT o.id, o.checkout_snapshot->>'payment_id' AS payment_id,
                jsonb_build_object('order_id',o.id,'payment_id',o.checkout_snapshot->>'payment_id',
                    'method',o.checkout_snapshot->>'payment_method','reference',o.checkout_snapshot->>'checkout_reference',
                    'amount',o.checkout_snapshot->'total','subtotal',o.checkout_snapshot->'subtotal',
                    'discount',o.checkout_snapshot->'discount','tax',o.checkout_snapshot->'tax','fees',o.checkout_snapshot->'fees',
                    'wallet_applied',o.checkout_snapshot->'wallet_applied','wallet_redemption_limit',o.checkout_snapshot->'wallet_redemption_limit',
                    'wallet_point_value_minor',o.checkout_snapshot->'wallet_point_value_minor',
                    'wallet_points',line_tender.points,
                    'cash_amount',o.checkout_snapshot #> '{cash_tender,amount}',
                    'cash_debit_id',o.checkout_snapshot #>> '{cash_tender,debit_id}',
                    'shipments',COALESCE(shipped.proof->'sources','[]'::jsonb),'address_id',o.checkout_snapshot #>> '{address,address_id}',
                    'reservation_id',o.checkout_snapshot->>'reservation_id',
                    'vendor_id',o.checkout_snapshot #>> '{lines,0,vendor_id}','photo_id',p.photo_asset_id,'delivery_event_id',ack.event_id,
                    'snapshot_sha256',encode(sha256(convert_to(o.checkout_snapshot::text,'UTF8')),'hex'),
                    'history_sha256',encode(sha256(convert_to(jsonb_build_array('closed-product-order-cash-shipped-v1',o.state_snapshot,shipped.proof->>'sha256',
                        p.policy_version,p.photo_asset_id,p.otp_verified,extract(epoch FROM p.signed_at),
                        extract(epoch FROM o.created_at),extract(epoch FROM o.updated_at),timeline.events,
                        (SELECT jsonb_agg(jsonb_build_array(r.idempotency_key,r.request_fingerprint,r.response_payload,
                            extract(epoch FROM r.created_at)) ORDER BY r.idempotency_key)
                            FROM replays r WHERE r.response_payload->>'id'=o.id::text))::text,'UTF8')),'hex')) AS source,
                (o.status='COMPLETED' AND o.state_snapshot->>'id'=o.id::text AND o.state_snapshot->>'status'=o.status
                    AND o.state_snapshot->'revision'=to_jsonb(o.revision) AND o.state_snapshot->'snapshot'=o.checkout_snapshot
                    AND NOT (o.state_snapshot ?| ARRAY['return','returns'])
                    AND COALESCE(o.checkout_snapshot->>'fulfillment_mode','') IN ('','STANDARD')
                    AND NOT o.checkout_snapshot?'qcommerce_route'
                    AND (NOT o.checkout_snapshot?'cash_tender' OR purchased_cash.proof IS NOT NULL)
                    AND (line_tender.points=0 AND o.checkout_snapshot #> '{wallet_applied,amount_minor}'='0'::jsonb
                        OR line_tender.points>0 AND o.checkout_snapshot->>'wallet_allocation_version'='per-unit-v1')
                    AND o.checkout_snapshot->>'checkout_reference' ~ '^checkout-[a-f0-9]{16}$'
                    AND o.checkout_snapshot->>'payment_id' ~ '^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$'
                    AND o.checkout_snapshot->>'reservation_id' ~ '^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$'
                    AND o.checkout_snapshot #>> '{address,address_id}' ~ '^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$'
                    AND o.checkout_snapshot #>> '{lines,0,vendor_id}' ~ '^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$'
                    AND line_tender.line_count BETWEEN 1 AND 250 AND line_tender.valid
                    AND CASE WHEN shipped.proof IS NOT NULL THEN
                        shipped.proof->'wallet_points'=to_jsonb(line_tender.points)
                        AND o.state_snapshot #>> '{timeline,-1,actor}' IN ('CUSTOMER','PLATFORM')
                    ELSE NOT o.state_snapshot?'shipments'
                        AND NOT EXISTS (SELECT 1 FROM ordering.shipments s WHERE s.order_id=o.id)
                        AND line_tender.single_vendor
                        AND o.state_snapshot #>> '{timeline,-1,actor}'='CUSTOMER'
                        AND p.policy_version='fulfillment-private-pod-v1' AND p.photo_asset_id IS NOT NULL
                        AND o.state_snapshot #>> '{proof,policy_version}'=p.policy_version
                        AND o.state_snapshot #>> '{proof,photo_asset_id}'=p.photo_asset_id::text
                        AND ack.matched=1 END
                    AND line_tender.points BETWEEN 0 AND 9007199254740991
                    AND isfinite(o.created_at) AND isfinite(o.updated_at) AND o.created_at<=o.updated_at AND o.updated_at<=p_cutoff
                    AND timeline.closed AND timeline.bounded
                    AND o.state_snapshot #>> '{timeline,-1,status}'='COMPLETED'
                    AND NOT EXISTS (SELECT 1 FROM ordering.return_cases r WHERE r.order_id=o.id)
                    AND NOT EXISTS (SELECT 1 FROM ordering.rejection_compensations c WHERE c.order_id=o.id)
                    AND NOT EXISTS (SELECT 1 FROM ordering.cancellation_compensations c WHERE c.order_id=o.id)
                    AND NOT EXISTS (SELECT 1 FROM ordering.shipment_rejection_compensations c WHERE c.order_id=o.id)
                    AND NOT EXISTS (SELECT 1 FROM ordering.return_compensations c WHERE c.order_id=o.id)) IS TRUE AS closed
            FROM orders o
            LEFT JOIN ordering.delivery_proofs p ON p.order_id=o.id
            CROSS JOIN LATERAL (SELECT CASE WHEN o.status='COMPLETED' AND o.checkout_snapshot?'cash_tender'
                THEN ordering.saved_address_cash_shipment_tender(o.checkout_snapshot) END AS proof OFFSET 0) purchased_cash
            CROSS JOIN LATERAL (SELECT CASE WHEN o.status='COMPLETED' AND o.state_snapshot?'shipments' THEN
                CASE WHEN o.checkout_snapshot?'cash_tender' THEN
                    ordering.saved_address_standard_cash_product_shipments(ROW(o.*)::ordering.orders,p_cutoff,purchased_cash.proof)
                ELSE ordering.saved_address_standard_product_shipments(ROW(o.*)::ordering.orders,p_cutoff) END
                END AS proof OFFSET 0) shipped
            CROSS JOIN LATERAL (
                SELECT count(*) AS line_count,sum(points) AS points,
                    bool_and((item.value->>'vendor_id' ~ '^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$'
                        AND points BETWEEN 0 AND 9007199254740991) IS TRUE) AS valid,
                    bool_and((item.value->>'vendor_id'=o.checkout_snapshot #>> '{lines,0,vendor_id}') IS TRUE) AS single_vendor
                FROM (SELECT value,CASE WHEN NOT value?'wallet_points' THEN 0::bigint
                    WHEN jsonb_typeof(value->'wallet_points')='number' AND pg_input_is_valid(value->>'wallet_points','bigint')
                        THEN (value->>'wallet_points')::bigint END AS points
                    FROM jsonb_array_elements(CASE WHEN jsonb_typeof(o.checkout_snapshot->'lines')='array'
                        THEN o.checkout_snapshot->'lines' ELSE '[]'::jsonb END) LIMIT 251) item
            ) line_tender
            CROSS JOIN LATERAL (
                SELECT count(*) AS matched,min(substring(r.idempotency_key FROM
                    '^delivery-sync-([a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12})-OUT_FOR_DELIVERY$')) AS event_id
                FROM replays r WHERE r.response_payload->>'id'=o.id::text
                    AND r.idempotency_key ~ '^delivery-sync-[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}-OUT_FOR_DELIVERY$'
                    AND r.response_payload->>'status'='DELIVERED_PENDING_CONFIRMATION'
                    AND r.response_payload #>> '{proof,policy_version}'=p.policy_version
                    AND r.response_payload #>> '{proof,photo_asset_id}'=p.photo_asset_id::text
            ) ack
            CROSS JOIN LATERAL (
                SELECT count(*)<=250 AND bool_and(isfinite(t.created_at) AND t.created_at<=p_cutoff) AS bounded,
                    count(*) FILTER (WHERE t.status='COMPLETED'
                        AND t.actor=CASE WHEN shipped.proof IS NULL THEN 'CUSTOMER' ELSE o.state_snapshot #>> '{timeline,-1,actor}' END)=1 AS closed,
                    jsonb_agg(jsonb_build_array(t.status,t.actor,t.reason,extract(epoch FROM t.created_at)) ORDER BY t.id) AS events
                FROM (SELECT * FROM ordering.timeline_events WHERE order_id=o.id ORDER BY id LIMIT 251) t
            ) timeline
        )
        SELECT CASE WHEN count(*)<=250 AND COALESCE(bool_and(closed),true) AND count(DISTINCT payment_id)=count(*)
            AND (SELECT count(*) FROM replays)<=500
            AND NOT EXISTS (SELECT 1 FROM replays r WHERE NOT isfinite(r.created_at) OR r.created_at>p_cutoff
                OR NOT EXISTS (SELECT 1 FROM orders o WHERE o.id::text=r.response_payload->>'id'
                    AND o.checkout_snapshot=r.response_payload->'snapshot'))
            THEN COALESCE(jsonb_agg(source ORDER BY id),'[]'::jsonb) END
        FROM checked
    );
END $$;
REVOKE ALL ON FUNCTION ordering.saved_address_cash_shipped_product_history(uuid,text,uuid,timestamptz) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION ordering.saved_address_cash_shipped_product_history(uuid,text,uuid,timestamptz) TO planext4u_commerce_owner;
RESET ROLE;
