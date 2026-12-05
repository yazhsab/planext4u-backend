SET ROLE planext4u_commerce_owner;

-- Booking decides which histories the erasure can safely leave intact.
-- Store only its exact closure proof in the same transaction as the erasure.
CREATE FUNCTION commerce.capture_saved_address_booking_history()
RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog AS $$
DECLARE proof text;
BEGIN
    -- The normal executor runs as the commerce owner. A privileged offline
    -- restore imports the exact recorded receipt, including its proof.
    IF current_user<>'planext4u_commerce_owner'
        OR to_regprocedure('booking.saved_address_closed_history_fingerprint(uuid,text,uuid,uuid[])') IS NULL THEN
        RETURN NEW;
    END IF;
    proof:=booking.saved_address_closed_history_fingerprint(NEW.tenant_id,NEW.country,NEW.customer_identity_id,'{}'::uuid[]);
    IF proof IS NULL THEN
        RAISE EXCEPTION 'booking closure changed during saved address erasure';
    END IF;
    IF proof<>'' THEN
        NEW.retained_purchase_history:=true;
        NEW.retained_booking_history_fingerprint:=proof;
    END IF;
    RETURN NEW;
END $$;
REVOKE ALL ON FUNCTION commerce.capture_saved_address_booking_history() FROM PUBLIC;

ALTER FUNCTION commerce.execute_saved_address_erasure(uuid,text,text,text,bigint,uuid,text)
    RENAME TO execute_saved_address_erasure_with_manifest;
REVOKE EXECUTE ON FUNCTION commerce.execute_saved_address_erasure_with_manifest(uuid,text,text,text,bigint,uuid,text) FROM planext4u_admin_runtime;

CREATE FUNCTION commerce.execute_saved_address_erasure(p_tenant uuid,p_country text,p_subject text,p_change text,p_revision bigint,p_evidence uuid,p_catalog text)
RETURNS text LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE outcome text;
BEGIN
    outcome:=commerce.execute_saved_address_erasure_with_manifest(p_tenant,p_country,p_subject,p_change,p_revision,p_evidence,p_catalog);
    IF outcome='ERASED' AND EXISTS (SELECT 1 FROM commerce.saved_address_erasure_receipts
        WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id::text=p_subject
          AND change_id=p_change AND retained_booking_history_fingerprint IS NOT NULL) THEN
        RETURN 'ERASED_RETAINING_HISTORY';
    END IF;
    RETURN outcome;
END $$;
REVOKE ALL ON FUNCTION commerce.execute_saved_address_erasure(uuid,text,text,text,bigint,uuid,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION commerce.execute_saved_address_erasure(uuid,text,text,text,bigint,uuid,text) TO planext4u_admin_runtime;

ALTER FUNCTION commerce.reapply_restored_saved_address_erasure(uuid,text,uuid,text)
    RENAME TO reapply_restored_saved_address_erasure_before_booking;

CREATE FUNCTION commerce.reapply_restored_booking_address_erasure(p_tenant uuid,p_country text,p_subject uuid,p_change text)
RETURNS text LANGUAGE plpgsql VOLATILE SET search_path=pg_catalog AS $$
DECLARE
    proof text;
    manifest commerce.saved_address_restore_manifests%ROWTYPE;
    addresses uuid[];
    replay_count integer;
BEGIN
    IF current_user<>'planext4u_commerce_owner' OR current_setting('transaction_isolation')<>'read committed'
        OR p_tenant IS NULL OR p_country IS NULL OR p_country NOT IN ('IN','NG') OR p_subject IS NULL
        OR p_change IS NULL OR p_change !~ '^change-[a-f0-9]{64}$'
        OR NOT pg_try_advisory_xact_lock(hashtextextended('commercialgeo:'||p_tenant::text,0))
        OR NOT pg_try_advisory_xact_lock(hashtextextended('saved-address:'||p_tenant::text||':'||p_country||':'||p_subject::text,0))
        THEN RETURN 'BLOCKED'; END IF;
    SELECT retained_booking_history_fingerprint INTO proof FROM commerce.saved_address_erasure_receipts
        WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=p_subject AND change_id=p_change;
    IF NOT FOUND THEN RETURN 'BLOCKED'; END IF;
    IF proof IS NULL THEN
        RETURN commerce.reapply_restored_saved_address_erasure_before_booking(p_tenant,p_country,p_subject,p_change);
    END IF;
    SELECT * INTO manifest FROM commerce.saved_address_restore_manifests WHERE change_id=p_change;
    IF NOT FOUND THEN RETURN 'MANIFEST_UNAVAILABLE'; END IF;
    IF to_regprocedure('booking.saved_address_closed_history_fingerprint(uuid,text,uuid,uuid[])') IS NULL THEN
        RETURN 'BLOCKED';
    END IF;

    -- An older snapshot can restore destination IDs inside copies retired
    -- after that snapshot. Verify those references before replaying deletion.
    WITH command_sample AS MATERIALIZED (
        SELECT command_type,idempotency_key,created_at,response_payload->>'id' AS address_id,address_replay_retired_at
        FROM commerce.checkout_commands
        WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=p_subject
          AND command_type IN ('ADDRESS_CREATE','ADDRESS_UPDATE')
        LIMIT 501
    ), references_to_check AS (
        SELECT id::text AS address_id FROM unnest(manifest.address_ids) AS saved(id)
        UNION
        SELECT snapshot #>> '{address,id}' FROM commerce.checkout_quotes
        WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=p_subject
          AND id=ANY(manifest.quote_ids) AND address_retired_at IS NULL
        UNION
        SELECT address_id FROM command_sample
        WHERE address_replay_retired_at IS NULL
          AND commerce.saved_address_replay_locator(p_change,command_type,idempotency_key,created_at)=ANY(manifest.address_replays)
    )
    SELECT ARRAY(SELECT CASE WHEN address_id ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
                            THEN address_id::uuid END FROM references_to_check),
           (SELECT count(*) FROM command_sample)
    INTO addresses,replay_count;
    IF replay_count>500 OR cardinality(addresses)>250 OR array_position(addresses,NULL) IS NOT NULL
        OR booking.saved_address_closed_history_fingerprint(p_tenant,p_country,p_subject,addresses) IS DISTINCT FROM proof
        THEN RETURN 'BLOCKED'; END IF;
    RETURN commerce.reapply_restored_saved_address_erasure_before_booking(p_tenant,p_country,p_subject,p_change);
EXCEPTION WHEN lock_not_available THEN RETURN 'BLOCKED';
END $$;
REVOKE ALL ON FUNCTION commerce.reapply_restored_booking_address_erasure(uuid,text,uuid,text) FROM PUBLIC;

CREATE FUNCTION commerce.reapply_restored_saved_address_erasure(p_tenant uuid,p_country text,p_subject uuid,p_change text)
RETURNS text LANGUAGE sql VOLATILE SET search_path=pg_catalog AS $$
    SELECT commerce.reapply_restored_booking_address_erasure(p_tenant,p_country,p_subject,p_change);
$$;
REVOKE ALL ON FUNCTION commerce.reapply_restored_saved_address_erasure(uuid,text,uuid,text) FROM PUBLIC;

ALTER TABLE commerce.saved_address_erasure_receipts ADD COLUMN retained_booking_history_fingerprint text
    CHECK (retained_booking_history_fingerprint IS NULL OR
        (retained_purchase_history AND retained_booking_history_fingerprint ~ '^[a-f0-9]{64}$'));
CREATE TRIGGER saved_address_receipt_booking_closure BEFORE INSERT ON commerce.saved_address_erasure_receipts
FOR EACH ROW EXECUTE FUNCTION commerce.capture_saved_address_booking_history();
RESET ROLE;
