SET ROLE planext4u_commerce_owner;

-- NULL is unsupported or incomplete. The empty string means no product
-- history. Read the purchased copy only; the underlying executor selects
-- independent address records and unused quote copies for retirement.
CREATE FUNCTION commerce.saved_address_exact_product_fingerprint(p_tenant uuid,p_country text,p_subject uuid,p_cutoff timestamptz)
RETURNS text LANGUAGE plpgsql VOLATILE SET search_path=pg_catalog AS $$
DECLARE
    sources jsonb;
    source jsonb;
    closure jsonb:='[]';
    payment_fingerprint text;
    delivery_fingerprint text;
    checkout_fingerprint text;
    source_count integer;
    row_count integer;
    terms record;
    amount bigint;
    method text;
    currency text;
BEGIN
    sources:=ordering.saved_address_exact_product_history(p_tenant,p_country,p_subject,p_cutoff);
    IF sources IS NULL THEN RETURN NULL; END IF;
    source_count:=jsonb_array_length(sources);
    IF source_count=0 THEN RETURN ''; END IF;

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
        IF (amount BETWEEN 1 AND 9007199254740991 AND
            ((p_country='IN' AND method='RAZORPAY' AND currency='INR') OR
             (p_country='NG' AND method='PAYSTACK' AND currency='NGN'))) IS NOT TRUE THEN RETURN NULL; END IF;

        SELECT i.id,i.idempotency_key,q.expires_at,
            encode(sha256(convert_to(jsonb_build_array('retained-checkout-v1',i.id,i.idempotency_key,i.request_fingerprint,
                i.authorized_terms,i.progress,extract(epoch FROM i.created_at),extract(epoch FROM i.updated_at),q.id,
                q.request_fingerprint,q.snapshot,extract(epoch FROM q.created_at),extract(epoch FROM q.expires_at),
                r.payment_id,r.order_id,r.reservation_id,extract(epoch FROM r.created_at),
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
            AND NOT (i.authorized_terms ?| ARRAY['PointAuthorizationVersion','CashAuthorizationVersion'])
            AND i.progress=jsonb_build_object('order_id',r.order_id,'payment_id',r.payment_id,'reservation_id',r.reservation_id)
            AND isfinite(i.created_at) AND isfinite(i.updated_at) AND i.created_at<=i.updated_at AND i.updated_at<=p_cutoff
            AND r.recovery_next_at IS NULL AND r.recovery_token IS NULL AND r.recovery_lease_until IS NULL
            AND r.wallet_debit_id IS NULL AND isfinite(r.created_at) AND r.created_at BETWEEN i.created_at AND p_cutoff
            AND c.address_replay_retired_at IS NULL AND isfinite(c.created_at) AND c.created_at BETWEEN i.created_at AND p_cutoff
            AND NOT (c.response_payload ?| ARRAY['wallet_debit','cash_wallet_debit'])
            AND c.response_payload #>> '{order,id}'=r.order_id::text
            AND encode(sha256(convert_to((c.response_payload #> '{order,snapshot}')::text,'UTF8')),'hex')=source->>'snapshot_sha256'
            AND c.response_payload #>> '{payment,id}'=r.payment_id::text
            AND c.response_payload #>> '{payment,order_reference}'=source->>'reference'
            AND c.response_payload #>> '{payment,method}'=method AND c.response_payload #> '{payment,amount}'=source->'amount'
            AND c.response_payload #>> '{reservation,id}'=r.reservation_id::text
            AND q.snapshot=i.authorized_terms->'Quote' AND q.snapshot=c.response_payload->'quote'
            AND q.snapshot #>> '{address,id}'=source->>'address_id' AND q.snapshot->'total'=source->'amount'
            AND q.snapshot->'wallet_points_redeemed'='0'::jsonb AND q.snapshot #> '{wallet_applied,amount_minor}'='0'::jsonb
            AND NOT (q.snapshot ?| ARRAY['cash_wallet_applied','qcommerce_route'])
            AND q.address_retired_at IS NULL AND isfinite(q.created_at) AND isfinite(q.expires_at)
            AND q.created_at<=i.created_at AND i.created_at<q.expires_at
            AND CASE WHEN pg_input_is_valid(q.snapshot->>'expires_at','timestamp with time zone')
                THEN abs(extract(epoch FROM ((q.snapshot->>'expires_at')::timestamptz-q.expires_at)))<=0.000001 END
        FOR UPDATE OF q NOWAIT;
        IF NOT FOUND THEN RETURN NULL; END IF;

        checkout_fingerprint:=terms.fingerprint;
        payment_fingerprint:=payment.saved_address_checkout_hosted_capture_fingerprint(p_tenant,p_country,p_subject,
            terms.id,terms.idempotency_key,(source->>'payment_id')::uuid,method,amount,currency,terms.expires_at,p_cutoff);
        IF payment_fingerprint IS NULL THEN RETURN NULL; END IF;
        delivery_fingerprint:=fulfillment.saved_address_delivered_product_fingerprint(p_tenant,p_country,p_subject,
            (source->>'vendor_id')::uuid,(source->>'order_id')::uuid,NULL::uuid,
            (source->>'photo_id')::uuid,(source->>'delivery_event_id')::uuid,p_cutoff);
        IF delivery_fingerprint IS NULL THEN RETURN NULL; END IF;
        closure:=closure||jsonb_build_array(jsonb_build_array(source->>'order_id',source->>'history_sha256',
            checkout_fingerprint,payment_fingerprint,delivery_fingerprint));
    END LOOP;
    RETURN encode(sha256(convert_to(jsonb_build_array('saved-address-product-closure-v1',p_tenant,p_country,p_subject,closure)::text,'UTF8')),'hex');
EXCEPTION WHEN lock_not_available THEN RETURN NULL;
END $$;
REVOKE ALL ON FUNCTION commerce.saved_address_exact_product_fingerprint(uuid,text,uuid,timestamptz) FROM PUBLIC;

CREATE FUNCTION commerce.capture_saved_address_product_history()
RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog AS $$
DECLARE fingerprint text;
BEGIN
    -- Exact original receipts can be restored offline. Normal dispatch
    -- supplies and rechecks the authoritative history in the erasure tx.
    IF current_user<>'planext4u_commerce_owner' THEN RETURN NEW; END IF;
    fingerprint:=commerce.saved_address_exact_product_fingerprint(NEW.tenant_id,NEW.country,NEW.customer_identity_id,
        NEW.erased_at-NEW.retention_days*interval '24 hours');
    IF fingerprint IS NULL THEN RAISE check_violation USING MESSAGE='product closure changed during saved address erasure'; END IF;
    IF fingerprint<>'' THEN NEW.retained_product_history_fingerprint:=fingerprint; END IF;
    RETURN NEW;
END $$;
REVOKE ALL ON FUNCTION commerce.capture_saved_address_product_history() FROM PUBLIC;

ALTER FUNCTION commerce.execute_saved_address_erasure(uuid,text,text,text,bigint,uuid,text)
    RENAME TO execute_saved_address_erasure_before_product;
REVOKE EXECUTE ON FUNCTION commerce.execute_saved_address_erasure_before_product(uuid,text,text,text,bigint,uuid,text) FROM planext4u_admin_runtime;

CREATE FUNCTION commerce.execute_saved_address_erasure(p_tenant uuid,p_country text,p_subject text,p_change text,p_revision bigint,p_evidence uuid,p_catalog text)
RETURNS text LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE days integer;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' OR p_tenant IS NULL OR (p_country IN ('IN','NG')) IS NOT TRUE
        OR (p_subject ~ '^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$') IS NOT TRUE
        OR p_subject='00000000-0000-0000-0000-000000000000'
        OR (p_change ~ '^change-[a-f0-9]{64}$') IS NOT TRUE
        OR admin.scoped_account_erasure_approved(p_tenant,p_country,p_subject,p_change,p_revision,p_evidence,'ERASE_SAVED_ADDRESSES') IS NOT TRUE
    THEN RETURN 'BLOCKED'; END IF;
    days:=configuration.scoped_account_erasure_retention_days(p_tenant,p_country,p_subject,p_revision,p_evidence,p_catalog,'transaction.saved_addresses');
    IF days IS NULL OR NOT pg_try_advisory_xact_lock(hashtextextended('commercialgeo:'||p_tenant::text,0))
        OR NOT pg_try_advisory_xact_lock(hashtextextended('saved-address:'||p_tenant::text||':'||p_country||':'||p_subject,0))
        OR identity.scoped_account_erasure_subject_effective(p_tenant,p_subject) IS NOT TRUE
    THEN RETURN 'BLOCKED'; END IF;
    IF NOT EXISTS (SELECT 1 FROM commerce.saved_address_erasure_receipts
        WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=p_subject::uuid)
        AND commerce.saved_address_exact_product_fingerprint(p_tenant,p_country,p_subject::uuid,clock_timestamp()-days*interval '24 hours') IS NULL
    THEN RETURN 'BLOCKED'; END IF;
    RETURN commerce.execute_saved_address_erasure_before_product(p_tenant,p_country,p_subject,p_change,p_revision,p_evidence,p_catalog);
END $$;
REVOKE ALL ON FUNCTION commerce.execute_saved_address_erasure(uuid,text,text,text,bigint,uuid,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION commerce.execute_saved_address_erasure(uuid,text,text,text,bigint,uuid,text) TO planext4u_admin_runtime;

ALTER FUNCTION commerce.reapply_restored_saved_address_erasure(uuid,text,uuid,text)
    RENAME TO reapply_restored_saved_address_erasure_before_product;

CREATE FUNCTION commerce.reapply_restored_saved_address_erasure(p_tenant uuid,p_country text,p_subject uuid,p_change text)
RETURNS text LANGUAGE plpgsql VOLATILE SET search_path=pg_catalog AS $$
DECLARE receipt commerce.saved_address_erasure_receipts%ROWTYPE;
BEGIN
    IF current_user<>'planext4u_commerce_owner' OR current_setting('transaction_isolation')<>'read committed'
        OR p_tenant IS NULL OR (p_country IN ('IN','NG')) IS NOT TRUE OR p_subject IS NULL
        OR (p_change ~ '^change-[a-f0-9]{64}$') IS NOT TRUE THEN RETURN 'BLOCKED'; END IF;
    SELECT * INTO receipt FROM commerce.saved_address_erasure_receipts
        WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=p_subject AND change_id=p_change;
    IF NOT FOUND THEN RETURN 'BLOCKED'; END IF;
    IF receipt.retained_product_history_fingerprint IS NOT NULL THEN
        -- Hold or policy drift requires separate review before an operator
        -- repeats this destructive transition in a restored database.
        IF configuration.scoped_account_erasure_retention_days(p_tenant,p_country,p_subject::text,receipt.policy_revision,
                receipt.evidence_id,receipt.catalog_fingerprint,'transaction.saved_addresses') IS DISTINCT FROM receipt.retention_days
            OR NOT pg_try_advisory_xact_lock(hashtextextended('commercialgeo:'||p_tenant::text,0))
            OR NOT pg_try_advisory_xact_lock(hashtextextended('saved-address:'||p_tenant::text||':'||p_country||':'||p_subject::text,0))
            OR commerce.saved_address_exact_product_fingerprint(p_tenant,p_country,p_subject,
                receipt.erased_at-receipt.retention_days*interval '24 hours') IS DISTINCT FROM receipt.retained_product_history_fingerprint
        THEN RETURN 'BLOCKED'; END IF;
    END IF;
    RETURN commerce.reapply_restored_saved_address_erasure_before_product(p_tenant,p_country,p_subject,p_change);
END $$;
REVOKE ALL ON FUNCTION commerce.reapply_restored_saved_address_erasure(uuid,text,uuid,text) FROM PUBLIC;

ALTER FUNCTION commerce.saved_address_erasure_ready() RENAME TO saved_address_erasure_ready_before_product;
REVOKE EXECUTE ON FUNCTION commerce.saved_address_erasure_ready_before_product() FROM planext4u_admin_runtime;
CREATE FUNCTION commerce.saved_address_erasure_ready()
RETURNS boolean LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT commerce.saved_address_erasure_ready_before_product()
        AND COALESCE(has_function_privilege(current_user,to_regprocedure('ordering.saved_address_exact_product_history(uuid,text,uuid,timestamptz)'),'EXECUTE'),false)
        AND COALESCE(has_function_privilege(current_user,to_regprocedure('payment.saved_address_checkout_hosted_capture_fingerprint(uuid,text,uuid,uuid,text,uuid,text,bigint,text,timestamptz,timestamptz)'),'EXECUTE'),false)
        AND COALESCE(has_function_privilege(current_user,to_regprocedure('fulfillment.saved_address_delivered_product_fingerprint(uuid,text,uuid,uuid,uuid,uuid,uuid,uuid,timestamptz)'),'EXECUTE'),false);
$$;
REVOKE ALL ON FUNCTION commerce.saved_address_erasure_ready() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION commerce.saved_address_erasure_ready() TO planext4u_admin_runtime;

ALTER TABLE commerce.saved_address_erasure_receipts ADD COLUMN retained_product_history_fingerprint text
    CHECK (retained_product_history_fingerprint IS NULL OR
        (retained_purchase_history AND retained_product_history_fingerprint ~ '^[a-f0-9]{64}$'));
CREATE TRIGGER saved_address_receipt_product_closure BEFORE INSERT ON commerce.saved_address_erasure_receipts
    FOR EACH ROW EXECUTE FUNCTION commerce.capture_saved_address_product_history();
RESET ROLE;
