SET ROLE planext4u_booking_owner;

-- Exact references can be retained under an actor other than the customer.
CREATE INDEX saved_address_booking_destination_exact ON booking.bookings ((service_address->>'address_id'))
    WHERE service_address->>'address_id' IS NOT NULL;
CREATE INDEX saved_address_booking_intent_destination_exact ON booking.creation_intents ((authorized_terms #>> '{Address,address_id}'))
    WHERE authorized_terms #>> '{Address,address_id}' IS NOT NULL;
CREATE INDEX saved_address_booking_intent_requested_exact ON booking.creation_intents ((authorized_terms #>> '{Request,address_id}'))
    WHERE authorized_terms #>> '{Request,address_id}' IS NOT NULL;
CREATE INDEX saved_address_booking_replay_address_exact ON booking.idempotency_records ((response_payload #>> '{service_address,address_id}'))
    WHERE response_payload #>> '{service_address,address_id}' IS NOT NULL;
CREATE INDEX saved_address_booking_replay_wrapped_address_exact ON booking.idempotency_records ((response_payload #>> '{booking,service_address,address_id}'))
    WHERE response_payload #>> '{booking,service_address,address_id}' IS NOT NULL;
CREATE INDEX saved_address_booking_replay_booking_exact ON booking.idempotency_records ((response_payload->>'id'));
CREATE INDEX saved_address_booking_replay_wrapped_booking_exact ON booking.idempotency_records ((response_payload #>> '{booking,id}'))
    WHERE response_payload #>> '{booking,id}' IS NOT NULL;
CREATE INDEX saved_address_booking_timeline ON booking.timeline_events (booking_id,status,actor_type,created_at);
CREATE INDEX saved_address_booking_dispute ON booking.disputes (booking_id);
CREATE INDEX saved_address_booking_balance ON booking.final_balance_intents (booking_id);

-- NULL means closure could not be proved. The empty string means there is no
-- booking history. A digest binds the exact closure set to a restore receipt.
CREATE FUNCTION booking.saved_address_closed_history_fingerprint(p_tenant uuid,p_country text,p_subject uuid,p_addresses uuid[])
RETURNS text LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    booking_ids uuid[];
    intent_ids uuid[];
    address_refs text[];
    replay_count integer;
    replay_invalid boolean;
    facts jsonb:='[]'::jsonb;
    item record;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' OR current_setting('transaction_read_only')<>'off'
        OR p_tenant IS NULL OR p_subject IS NULL
        OR p_tenant='00000000-0000-0000-0000-000000000000'::uuid OR p_subject='00000000-0000-0000-0000-000000000000'::uuid
        OR p_country IS NULL OR p_country NOT IN ('IN','NG') OR p_addresses IS NULL
        OR COALESCE(array_ndims(p_addresses),1)<>1 OR cardinality(p_addresses)>250 THEN RETURN NULL; END IF;
    IF array_position(p_addresses,NULL) IS NOT NULL
        OR array_position(p_addresses,'00000000-0000-0000-0000-000000000000'::uuid) IS NOT NULL
        OR NOT pg_try_advisory_xact_lock(hashtextextended('saved-address:'||p_tenant::text||':'||p_country||':'||p_subject::text,0))
        THEN RETURN NULL; END IF;

    -- Booking mutations lock the parent before updating evidence or recording
    -- a replay. The existing saved-address scope fence blocks new bookings and
    -- creation intents for this subject while the proof is being consumed.
    SELECT ARRAY(SELECT id FROM booking.bookings WHERE tenant_id=p_tenant AND country=p_country
        AND customer_identity_id=p_subject LIMIT 251 FOR UPDATE NOWAIT) INTO booking_ids;
    SELECT ARRAY(SELECT id FROM booking.creation_intents WHERE tenant_id=p_tenant AND country=p_country
        AND customer_identity_id=p_subject LIMIT 251 FOR UPDATE NOWAIT) INTO intent_ids;
    IF cardinality(booking_ids)>250 OR cardinality(intent_ids)<>cardinality(booking_ids)
        OR NOT (booking_ids @> intent_ids) THEN RETURN NULL; END IF;
    IF EXISTS (SELECT 1 FROM booking.disputes WHERE booking_id=ANY(booking_ids))
        OR EXISTS (SELECT 1 FROM booking.final_balance_intents WHERE booking_id=ANY(booking_ids))
        OR EXISTS (SELECT 1 FROM booking.final_balance_intents WHERE tenant_id=p_tenant AND country=p_country
            AND customer_identity_id=p_subject) THEN RETURN NULL; END IF;

    FOR item IN
        SELECT b.id,b.provider_id,b.payment_id,b.price_minor,b.currency,b.service_address,e.photo_asset_id,e.captured_at,
            (p.terms_valid IS TRUE AND b.status='COMPLETED' AND b.provider_id<>p_subject
            AND b.start_otp_digest IS NULL AND b.start_otp_expires_at IS NULL AND b.start_otp_ciphertext IS NULL
            AND isfinite(b.created_at) AND isfinite(b.updated_at) AND b.created_at<=b.updated_at
            AND b.amount_due_minor=b.price_minor AND b.offering_snapshot->>'payment_mode'='FULL'
            AND b.offering_snapshot->>'provider_id'=b.provider_id::text AND b.wallet_debit_entry_id IS NULL
            AND b.payment_snapshot->>'id'=b.payment_id::text AND b.payment_snapshot->>'order_reference'=b.id::text
            AND b.payment_snapshot->>'method'=CASE p_country WHEN 'IN' THEN 'RAZORPAY' ELSE 'PAYSTACK' END
            AND b.payment_snapshot->>'status' IN ('CAPTURED','RECONCILED')
            AND b.payment_snapshot->'amount'=jsonb_build_object('amount_minor',b.price_minor,'currency',b.currency)
            AND b.service_address->>'address_id' ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
            AND b.service_address->>'address_id'<>'00000000-0000-0000-0000-000000000000'
            AND jsonb_typeof(b.service_address->'revision')='number'
            AND b.service_address->>'revision' ~ '^[1-9][0-9]{0,18}$'
            AND b.service_address->>'country'=p_country AND length(btrim(b.service_address->>'line1')) BETWEEN 1 AND 200
            AND length(btrim(b.service_address->>'locality')) BETWEEN 2 AND 120
            AND b.service_address->>'postal_code' ~ '^[A-Za-z0-9][A-Za-z0-9 -]{2,11}$'
            AND i.state='COMPLETED' AND i.next_attempt_at IS NULL AND i.lease_token IS NULL AND i.lease_until IS NULL
            AND COALESCE(i.progress->'CancellationRequired','false'::jsonb)='false'::jsonb
            AND COALESCE(i.progress->>'WalletDebitID','')='' AND COALESCE(i.progress #>> '{Cash,debit_id}','')=''
            AND COALESCE(i.progress #>> '{Cash,reservation_id}','')=''
            AND i.authorized_terms->>'Key'=i.idempotency_key AND i.authorized_terms->'Offering'=b.offering_snapshot
            AND i.authorized_terms->'Address'=b.service_address
            AND i.authorized_terms #>> '{Request,address_id}'=b.service_address->>'address_id'
            AND i.authorized_terms #>> '{Request,hold_id}'=i.hold_id::text
            AND i.authorized_terms #>> '{Slot,id}'=i.slot_id::text
            AND h.tenant_id=p_tenant AND h.country=p_country AND h.customer_identity_id=p_subject
            AND h.slot_id=i.slot_id AND h.status='CONSUMED' AND upper(h.postal_code)=upper(b.service_address->>'postal_code')
            AND (CASE WHEN r.has_tender THEN r.valid AND r.tender->'wallet_points'='0'::jsonb
                AND r.tender->'cash_wallet_applied'=jsonb_build_object('amount_minor',0,'currency',b.currency)
                AND r.tender->'external_due'=b.payment_snapshot->'amount'
                ELSE COALESCE(i.authorized_terms #> '{Request,wallet_points}','0'::jsonb)='0'::jsonb
                AND COALESCE(i.authorized_terms #> '{Request,cash_wallet_minor}','0'::jsonb)='0'::jsonb END)
            AND e.submitted_by=b.provider_id AND e.photo_asset_id<>'00000000-0000-0000-0000-000000000000'::uuid
            AND isfinite(e.captured_at) AND e.captured_at BETWEEN b.created_at AND b.updated_at
            AND EXISTS (SELECT 1 FROM booking.timeline_events done WHERE done.booking_id=b.id
                AND done.status='COMPLETED' AND done.actor_type='CUSTOMER' AND done.created_at BETWEEN e.captured_at AND b.updated_at
                AND EXISTS (SELECT 1 FROM booking.timeline_events submitted WHERE submitted.booking_id=b.id
                    AND submitted.status='COMPLETED_PENDING_CONFIRMATION' AND submitted.actor_type='PROVIDER'
                    AND submitted.created_at BETWEEN e.captured_at AND done.created_at))
            AND NOT EXISTS (SELECT 1 FROM booking.timeline_events extra WHERE extra.booking_id=b.id LIMIT 1 OFFSET 100)
            AND NOT EXISTS (SELECT 1 FROM booking.timeline_events unknown WHERE unknown.booking_id=b.id
                AND unknown.status NOT IN ('PENDING_PAYMENT','REQUESTED','ACCEPTED','PROVIDER_EN_ROUTE','ARRIVED','START_OTP_REQUIRED',
                    'IN_PROGRESS','COMPLETION_EVIDENCE_REQUIRED','COMPLETED_PENDING_CONFIRMATION','COMPLETED','RESCHEDULE_REQUESTED'))
            ) IS TRUE AS closed
        FROM booking.bookings b JOIN booking.creation_intents i ON i.id=b.id
        LEFT JOIN booking.slot_holds h ON h.id=i.hold_id
        LEFT JOIN booking.completion_evidence e ON e.booking_id=b.id
        JOIN booking.purchased_booking_terms p ON p.id=b.id
        JOIN booking.reviewed_purchase_terms r ON r.id=b.id
        WHERE b.id=ANY(booking_ids) ORDER BY b.id
    LOOP
        IF NOT item.closed OR payment.saved_address_booking_deposit_closed(p_tenant,p_country,p_subject,item.id,item.payment_id,
            CASE p_country WHEN 'IN' THEN 'RAZORPAY' ELSE 'PAYSTACK' END,item.price_minor,item.currency::text) IS DISTINCT FROM true
            THEN RETURN NULL; END IF;
        facts:=facts||jsonb_build_array(jsonb_build_array(item.id,item.payment_id,item.provider_id,
            item.price_minor,item.currency,item.service_address,
            item.photo_asset_id,extract(epoch FROM item.captured_at)));
    END LOOP;
    IF jsonb_array_length(facts)<>cardinality(booking_ids) THEN RETURN NULL; END IF;

    SELECT ARRAY(SELECT id::text FROM unnest(p_addresses) AS given(id)
        UNION SELECT service_address->>'address_id' FROM booking.bookings WHERE id=ANY(booking_ids)) INTO address_refs;
    IF EXISTS (SELECT 1 FROM booking.bookings WHERE service_address->>'address_id'=ANY(address_refs) AND id<>ALL(booking_ids))
        OR EXISTS (SELECT 1 FROM booking.creation_intents
            WHERE authorized_terms #>> '{Address,address_id}'=ANY(address_refs) AND id<>ALL(intent_ids))
        OR EXISTS (SELECT 1 FROM booking.creation_intents
            WHERE authorized_terms #>> '{Request,address_id}'=ANY(address_refs) AND id<>ALL(intent_ids)) THEN RETURN NULL; END IF;

    -- Gather both customer-keyed and provider-keyed rows by exact references.
    -- Bound every indexed branch before de-duplicating by the replay key.
    WITH refs AS MATERIALIZED (
        (SELECT tenant_id,country,subject_id,idempotency_key FROM booking.idempotency_records
            WHERE tenant_id=p_tenant AND country=p_country AND subject_id=p_subject LIMIT 1001)
        UNION (SELECT tenant_id,country,subject_id,idempotency_key FROM booking.idempotency_records
            WHERE response_payload #>> '{service_address,address_id}'=ANY(address_refs) LIMIT 1001)
        UNION (SELECT tenant_id,country,subject_id,idempotency_key FROM booking.idempotency_records
            WHERE response_payload #>> '{booking,service_address,address_id}'=ANY(address_refs) LIMIT 1001)
        UNION (SELECT tenant_id,country,subject_id,idempotency_key FROM booking.idempotency_records
            WHERE response_payload->>'id'=ANY(booking_ids::text[]) LIMIT 1001)
        UNION (SELECT tenant_id,country,subject_id,idempotency_key FROM booking.idempotency_records
            WHERE response_payload #>> '{booking,id}'=ANY(booking_ids::text[]) LIMIT 1001)
    ), replays AS (
        SELECT k.tenant_id,k.country,k.subject_id,k.idempotency_key,split_part(k.idempotency_key,':',1) AS command,
            CASE WHEN r.response_payload ? 'booking' THEN r.response_payload->'booking' ELSE r.response_payload END AS payload,
            r.response_payload ? 'booking' AND (r.response_payload ? 'id' OR r.response_payload ? 'service_address') AS ambiguous
        FROM refs k JOIN booking.idempotency_records r USING(tenant_id,country,subject_id,idempotency_key)
    )
    SELECT count(*),COALESCE(bool_or((r.tenant_id=p_tenant AND r.country=p_country AND NOT r.ambiguous
        AND r.idempotency_key ~ '^[a-z-]+:[A-Za-z0-9._:-]{16,128}$'
        AND jsonb_typeof(r.payload)='object' AND (
            (r.command='hold' AND r.subject_id=p_subject AND r.payload->>'status'='HELD' AND NOT r.payload ? 'service_address'
                AND EXISTS (SELECT 1 FROM booking.slot_holds h WHERE h.tenant_id=p_tenant AND h.country=p_country
                    AND h.customer_identity_id=p_subject AND h.id=CASE WHEN r.payload->>'id' ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
                        THEN (r.payload->>'id')::uuid END))
            OR EXISTS (SELECT 1 FROM booking.bookings b WHERE b.id=ANY(booking_ids) AND b.id::text=r.payload->>'id'
                AND (r.subject_id=p_subject AND r.command IN ('create','confirm-payment','reschedule','confirm-completion')
                    OR r.subject_id=b.provider_id AND r.command IN ('provider-transition','service-start','service-complete'))
                AND (CASE r.command
                    WHEN 'create' THEN r.payload->>'status' IN ('PENDING_PAYMENT','REQUESTED')
                    WHEN 'confirm-payment' THEN r.payload->>'status'='REQUESTED'
                    WHEN 'reschedule' THEN r.payload->>'status'='REQUESTED'
                    WHEN 'confirm-completion' THEN r.payload->>'status'='COMPLETED'
                    WHEN 'provider-transition' THEN r.payload->>'status' IN ('ACCEPTED','PROVIDER_EN_ROUTE','ARRIVED','START_OTP_REQUIRED','COMPLETION_EVIDENCE_REQUIRED')
                    WHEN 'service-start' THEN r.payload->>'status'='IN_PROGRESS'
                    WHEN 'service-complete' THEN r.payload->>'status'='COMPLETED_PENDING_CONFIRMATION'
                    ELSE false END)
                AND (NOT r.payload ? 'service_address' OR r.payload->'service_address'=b.service_address))
        )) IS DISTINCT FROM true),false)
    INTO replay_count,replay_invalid FROM replays r;
    IF replay_count>1000 OR replay_invalid THEN RETURN NULL; END IF;
    IF cardinality(booking_ids)=0 THEN
        IF replay_count<>0 THEN RETURN NULL; END IF;
        RETURN '';
    END IF;
    RETURN encode(sha256(convert_to(facts::text,'UTF8')),'hex');
EXCEPTION WHEN lock_not_available THEN RETURN NULL;
END $$;
REVOKE ALL ON FUNCTION booking.saved_address_closed_history_fingerprint(uuid,text,uuid,uuid[]) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION booking.saved_address_closed_history_fingerprint(uuid,text,uuid,uuid[]) TO planext4u_commerce_owner;

CREATE FUNCTION booking.saved_address_closed_history(p_tenant uuid,p_country text,p_subject uuid,p_addresses uuid[])
RETURNS text LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE proof text;
BEGIN
    proof:=booking.saved_address_closed_history_fingerprint(p_tenant,p_country,p_subject,p_addresses);
    IF proof IS NULL THEN RETURN 'BLOCKED'; END IF;
    IF proof='' THEN RETURN 'NONE'; END IF;
    RETURN 'CLOSED';
END $$;
REVOKE ALL ON FUNCTION booking.saved_address_closed_history(uuid,text,uuid,uuid[]) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION booking.saved_address_closed_history(uuid,text,uuid,uuid[]) TO planext4u_commerce_owner;

CREATE OR REPLACE FUNCTION booking.saved_address_history_retained(p_tenant uuid,p_country text,p_subject uuid,p_addresses uuid[])
RETURNS boolean LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    -- Keep the original conservative behavior during an owner-only upgrade.
    IF to_regprocedure('commerce.reapply_restored_booking_address_erasure(uuid,text,uuid,text)') IS NOT NULL THEN
        RETURN booking.saved_address_closed_history_fingerprint(p_tenant,p_country,p_subject,p_addresses) IS NULL;
    END IF;
    RETURN cardinality(p_addresses)>1000
        OR EXISTS (SELECT 1 FROM booking.bookings WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=p_subject)
        OR EXISTS (SELECT 1 FROM booking.creation_intents WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=p_subject)
        OR EXISTS (SELECT 1 FROM booking.idempotency_records WHERE tenant_id=p_tenant AND country=p_country AND subject_id=p_subject)
        OR EXISTS (SELECT 1 FROM booking.idempotency_records WHERE tenant_id=p_tenant AND country=p_country
            AND response_payload #>> '{service_address,address_id}'=ANY(p_addresses::text[]))
        OR EXISTS (SELECT 1 FROM booking.idempotency_records WHERE tenant_id=p_tenant AND country=p_country
            AND response_payload #>> '{booking,service_address,address_id}'=ANY(p_addresses::text[]));
END $$;
RESET ROLE;
