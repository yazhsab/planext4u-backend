SET ROLE planext4u_commerce_owner;

CREATE TABLE commerce.saved_address_restore_manifests (
    change_id text PRIMARY KEY REFERENCES commerce.saved_address_erasure_receipts(change_id),
    address_ids uuid[] NOT NULL CHECK (cardinality(address_ids) BETWEEN 0 AND 500 AND array_position(address_ids,NULL) IS NULL),
    quote_ids uuid[] NOT NULL CHECK (cardinality(quote_ids) BETWEEN 0 AND 500 AND array_position(quote_ids,NULL) IS NULL),
    address_replays bytea[] NOT NULL CHECK (cardinality(address_replays) BETWEEN 0 AND 500 AND array_position(address_replays,NULL) IS NULL),
    quote_replays bytea[] NOT NULL CHECK (cardinality(quote_replays) BETWEEN 0 AND 500 AND array_position(quote_replays,NULL) IS NULL)
);
REVOKE ALL ON commerce.saved_address_restore_manifests FROM PUBLIC;
CREATE TRIGGER saved_address_restore_manifest_immutable
BEFORE UPDATE OR DELETE ON commerce.saved_address_restore_manifests
FOR EACH ROW EXECUTE FUNCTION commerce.protect_saved_address_erasure_receipt();
CREATE TRIGGER saved_address_restore_manifest_no_truncate
BEFORE TRUNCATE ON commerce.saved_address_restore_manifests
FOR EACH STATEMENT EXECUTE FUNCTION commerce.protect_saved_address_erasure_receipt();

-- Bind each replay to its original type, idempotency key and creation time
-- without retaining any request or response content in the restore manifest.
CREATE FUNCTION commerce.saved_address_replay_locator(p_change text,p_type text,p_key text,p_created timestamptz)
RETURNS bytea LANGUAGE sql IMMUTABLE STRICT SET search_path=pg_catalog AS $$
    SELECT sha256(convert_to(jsonb_build_array(p_change,p_type,p_key,extract(epoch FROM p_created))::text,'UTF8'));
$$;
REVOKE ALL ON FUNCTION commerce.saved_address_replay_locator(text,text,text,timestamptz) FROM PUBLIC;

ALTER FUNCTION commerce.execute_saved_address_erasure(uuid,text,text,text,bigint,uuid,text)
    RENAME TO execute_saved_address_erasure_without_manifest;
REVOKE EXECUTE ON FUNCTION commerce.execute_saved_address_erasure_without_manifest(uuid,text,text,text,bigint,uuid,text) FROM planext4u_admin_runtime;

CREATE FUNCTION commerce.execute_saved_address_erasure(p_tenant uuid,p_country text,p_subject text,p_change text,p_revision bigint,p_evidence uuid,p_catalog text)
RETURNS text LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    subject_id uuid;
    outcome text;
    receipt commerce.saved_address_erasure_receipts%ROWTYPE;
    addresses uuid[];
    quotes uuid[];
    address_commands bytea[];
    quote_commands bytea[];
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' OR p_tenant IS NULL OR p_country IS NULL OR p_country NOT IN ('IN','NG')
        OR p_subject IS NULL OR p_subject !~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
        OR p_change IS NULL OR p_change !~ '^change-[a-f0-9]{64}$'
        OR p_subject='00000000-0000-0000-0000-000000000000' THEN RETURN 'BLOCKED'; END IF;
    IF admin.scoped_account_erasure_approved(p_tenant,p_country,p_subject,p_change,p_revision,p_evidence,'ERASE_SAVED_ADDRESSES') IS DISTINCT FROM true
        THEN RETURN 'BLOCKED'; END IF;
    IF configuration.scoped_account_erasure_retention_days(p_tenant,p_country,p_subject,p_revision,p_evidence,p_catalog,'transaction.saved_addresses') IS NULL
        THEN RETURN 'BLOCKED'; END IF;
    IF NOT pg_try_advisory_xact_lock(hashtextextended('commercialgeo:'||p_tenant::text,0))
        OR NOT pg_try_advisory_xact_lock(hashtextextended('saved-address:'||p_tenant::text||':'||p_country||':'||p_subject,0))
        THEN RETURN 'BLOCKED'; END IF;
    subject_id:=p_subject::uuid;
    IF EXISTS (SELECT 1 FROM commerce.saved_address_erasure_receipts
        WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=subject_id) THEN
        RETURN commerce.execute_saved_address_erasure_without_manifest(p_tenant,p_country,p_subject,p_change,p_revision,p_evidence,p_catalog);
    END IF;

    SELECT ARRAY(SELECT id FROM (SELECT id FROM commerce.customer_addresses
        WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=subject_id LIMIT 501) AS bounded
        ORDER BY id) INTO addresses;
    IF cardinality(addresses)>500 THEN RETURN 'BLOCKED'; END IF;
    outcome:=commerce.execute_saved_address_erasure_without_manifest(p_tenant,p_country,p_subject,p_change,p_revision,p_evidence,p_catalog);
    IF outcome NOT IN ('ERASED','ERASED_RETAINING_HISTORY') THEN RETURN outcome; END IF;

    SELECT * INTO STRICT receipt FROM commerce.saved_address_erasure_receipts
        WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=subject_id AND change_id=p_change;
    SELECT ARRAY(SELECT id FROM commerce.checkout_quotes
        WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=subject_id AND address_retired_at=receipt.erased_at
        ORDER BY id LIMIT 501) INTO quotes;
    SELECT COALESCE(array_agg(locator ORDER BY locator) FILTER (WHERE command_type IN ('ADDRESS_CREATE','ADDRESS_UPDATE')),'{}'::bytea[]),
           COALESCE(array_agg(locator ORDER BY locator) FILTER (WHERE command_type='QUOTE'),'{}'::bytea[])
    INTO address_commands,quote_commands
    FROM (SELECT command_type,commerce.saved_address_replay_locator(p_change,command_type,idempotency_key,created_at) AS locator
        FROM commerce.checkout_commands WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=subject_id
          AND address_replay_retired_at=receipt.erased_at LIMIT 1001) AS commands;
    IF (cardinality(addresses),cardinality(quotes),cardinality(address_commands),cardinality(quote_commands))
        IS DISTINCT FROM (receipt.addresses_removed,receipt.quote_addresses_redacted,receipt.address_replays_retired,receipt.quote_replays_retired)
        THEN RAISE EXCEPTION 'saved address restore manifest does not match erasure receipt'; END IF;
    INSERT INTO commerce.saved_address_restore_manifests VALUES(p_change,addresses,quotes,address_commands,quote_commands);
    RETURN outcome;
END $$;
REVOKE ALL ON FUNCTION commerce.execute_saved_address_erasure(uuid,text,text,text,bigint,uuid,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION commerce.execute_saved_address_erasure(uuid,text,text,text,bigint,uuid,text) TO planext4u_admin_runtime;

-- Owner-only restore writes may make the same narrow transition as the
-- original erasure, and only for rows in the matching immutable manifest.
CREATE OR REPLACE FUNCTION commerce.fence_saved_address_write()
RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
    IF TG_OP='UPDATE' AND (OLD.tenant_id,OLD.country,OLD.customer_identity_id) IS DISTINCT FROM
        (NEW.tenant_id,NEW.country,NEW.customer_identity_id) THEN RAISE EXCEPTION 'saved address source scope is immutable'; END IF;
    IF TG_TABLE_NAME='checkout_quotes' THEN
        IF TG_OP='UPDATE' AND OLD.address_retired_at IS NOT NULL THEN RAISE EXCEPTION 'retired checkout quote is immutable'; END IF;
        IF NEW.address_retired_at IS NOT NULL AND current_user <> 'planext4u_commerce_owner' THEN
            RAISE EXCEPTION 'redacting quote addresses requires the owner';
        END IF;
        IF TG_OP='UPDATE' AND current_user='planext4u_commerce_owner' AND NEW.address_retired_at IS NOT NULL
            AND NEW.snapshot=OLD.snapshot-'address'
            AND to_jsonb(NEW)-ARRAY['snapshot','address_retired_at']=to_jsonb(OLD)-ARRAY['snapshot','address_retired_at'] THEN
            IF EXISTS (SELECT 1 FROM commerce.saved_address_erasure_receipts r
                JOIN commerce.saved_address_restore_manifests m USING(change_id)
                WHERE r.tenant_id=OLD.tenant_id AND r.country=OLD.country AND r.customer_identity_id=OLD.customer_identity_id
                  AND r.erased_at=NEW.address_retired_at AND OLD.id=ANY(m.quote_ids))
            THEN RETURN NEW; END IF;
        END IF;
    END IF;
    IF NOT commerce.saved_address_write_allowed(NEW.tenant_id,NEW.country,NEW.customer_identity_id) THEN
        RAISE SQLSTATE 'P4E02' USING MESSAGE='saved address source cannot be written';
    END IF;
    RETURN NEW;
END $$;

CREATE OR REPLACE FUNCTION commerce.fence_checkout_address_replay()
RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
    IF TG_OP<>'INSERT' AND OLD.address_replay_retired_at IS NOT NULL THEN
        RAISE EXCEPTION 'retired address replay is immutable';
    END IF;
    IF TG_OP='DELETE' THEN RETURN OLD; END IF;
    IF TG_OP='UPDATE' AND (OLD.tenant_id,OLD.country,OLD.customer_identity_id,OLD.command_type,OLD.idempotency_key) IS DISTINCT FROM
        (NEW.tenant_id,NEW.country,NEW.customer_identity_id,NEW.command_type,NEW.idempotency_key) THEN
        RAISE EXCEPTION 'checkout replay scope is immutable';
    END IF;
    IF NEW.address_replay_retired_at IS NOT NULL AND current_user <> 'planext4u_commerce_owner' THEN
        RAISE EXCEPTION 'retiring address replays requires the owner';
    END IF;
    IF TG_OP='UPDATE' AND current_user='planext4u_commerce_owner' AND NEW.address_replay_retired_at IS NOT NULL
        AND NEW.request_fingerprint=repeat('0',64)
        AND to_jsonb(NEW)-ARRAY['response_payload','request_fingerprint','address_replay_retired_at']=
            to_jsonb(OLD)-ARRAY['response_payload','request_fingerprint','address_replay_retired_at'] THEN
        IF EXISTS (SELECT 1 FROM commerce.saved_address_erasure_receipts r
            JOIN commerce.saved_address_restore_manifests m USING(change_id)
            WHERE r.tenant_id=OLD.tenant_id AND r.country=OLD.country AND r.customer_identity_id=OLD.customer_identity_id
              AND r.erased_at=NEW.address_replay_retired_at
              AND (OLD.command_type IN ('ADDRESS_CREATE','ADDRESS_UPDATE') AND NEW.response_payload='{}'::jsonb
                   AND commerce.saved_address_replay_locator(r.change_id,OLD.command_type,OLD.idempotency_key,OLD.created_at)=ANY(m.address_replays)
                OR OLD.command_type='QUOTE' AND NEW.response_payload=OLD.response_payload-'address'
                   AND commerce.saved_address_replay_locator(r.change_id,OLD.command_type,OLD.idempotency_key,OLD.created_at)=ANY(m.quote_replays)))
        THEN RETURN NEW; END IF;
    END IF;
    IF NEW.command_type IN ('ADDRESS_CREATE','ADDRESS_UPDATE','QUOTE','PLACE') AND
        NOT commerce.saved_address_write_allowed(NEW.tenant_id,NEW.country,NEW.customer_identity_id) THEN
        RAISE SQLSTATE 'P4E02' USING MESSAGE='saved address replay cannot be written';
    END IF;
    RETURN NEW;
END $$;

CREATE FUNCTION commerce.reapply_restored_saved_address_erasure(p_tenant uuid,p_country text,p_subject uuid,p_change text)
RETURNS text LANGUAGE plpgsql VOLATILE SET search_path=pg_catalog AS $$
DECLARE
    receipt commerce.saved_address_erasure_receipts%ROWTYPE;
    manifest commerce.saved_address_restore_manifests%ROWTYPE;
    cutoff timestamptz;
BEGIN
    IF current_user<>'planext4u_commerce_owner' OR current_setting('transaction_isolation')<>'read committed'
        OR p_tenant IS NULL OR p_country IS NULL OR p_country NOT IN ('IN','NG') OR p_subject IS NULL
        OR p_change IS NULL OR p_change !~ '^change-[a-f0-9]{64}$'
        OR NOT pg_try_advisory_xact_lock(hashtextextended('commercialgeo:'||p_tenant::text,0))
        OR NOT pg_try_advisory_xact_lock(hashtextextended('saved-address:'||p_tenant::text||':'||p_country||':'||p_subject::text,0))
        THEN RETURN 'BLOCKED'; END IF;
    SELECT * INTO receipt FROM commerce.saved_address_erasure_receipts
        WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=p_subject AND change_id=p_change;
    IF NOT FOUND OR NOT isfinite(receipt.erased_at) THEN RETURN 'BLOCKED'; END IF;
    SELECT * INTO manifest FROM commerce.saved_address_restore_manifests WHERE change_id=p_change;
    IF NOT FOUND THEN RETURN 'MANIFEST_UNAVAILABLE'; END IF;
    IF (cardinality(manifest.address_ids),cardinality(manifest.quote_ids),cardinality(manifest.address_replays),cardinality(manifest.quote_replays))
        IS DISTINCT FROM (receipt.addresses_removed,receipt.quote_addresses_redacted,receipt.address_replays_retired,receipt.quote_replays_retired)
        THEN RETURN 'BLOCKED'; END IF;
    cutoff:=receipt.erased_at-receipt.retention_days*interval '24 hours';
    IF (SELECT count(*) FROM (SELECT 1 FROM commerce.customer_addresses
            WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=p_subject LIMIT 501) AS addresses)>500
       OR (SELECT count(*) FROM (SELECT 1 FROM commerce.checkout_place_intents
            WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=p_subject LIMIT 501) AS intents)>500
       OR (SELECT count(*) FROM (SELECT 1 FROM commerce.checkout_commands
            WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=p_subject
              AND command_type IN ('ADDRESS_CREATE','ADDRESS_UPDATE','QUOTE','PLACE') LIMIT 1501) AS replays)>1500
        THEN RETURN 'BLOCKED'; END IF;
    IF EXISTS (SELECT 1 FROM commerce.customer_addresses WHERE id=ANY(manifest.address_ids)
          AND (tenant_id,country,customer_identity_id) IS DISTINCT FROM (p_tenant,p_country,p_subject))
      OR EXISTS (SELECT 1 FROM commerce.customer_addresses
        WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=p_subject
          AND (id<>ALL(manifest.address_ids) OR NOT isfinite(updated_at) OR updated_at>cutoff))
      OR EXISTS (SELECT 1 FROM commerce.checkout_quotes WHERE id=ANY(manifest.quote_ids) AND (
          (tenant_id,country,customer_identity_id) IS DISTINCT FROM (p_tenant,p_country,p_subject)
          OR address_retired_at IS NOT NULL AND address_retired_at<>receipt.erased_at
          OR address_retired_at IS NULL AND (NOT isfinite(expires_at) OR expires_at>cutoff
              OR NOT commerce.saved_address_quote_can_redact(snapshot,id,cutoff))))
      OR EXISTS (SELECT 1 FROM commerce.checkout_place_intents
          WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=p_subject
            AND authorized_terms #>> '{Quote,id}'=ANY(manifest.quote_ids::text[]))
      OR EXISTS (SELECT 1 FROM commerce.checkout_commands
          WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=p_subject AND command_type='PLACE'
            AND response_payload #>> '{quote,id}'=ANY(manifest.quote_ids::text[]))
      OR EXISTS (SELECT 1 FROM commerce.checkout_commands c
          WHERE c.tenant_id=p_tenant AND c.country=p_country AND c.customer_identity_id=p_subject
            AND c.command_type IN ('ADDRESS_CREATE','ADDRESS_UPDATE','QUOTE')
            AND (c.command_type IN ('ADDRESS_CREATE','ADDRESS_UPDATE') AND c.address_replay_retired_at IS NULL
                AND commerce.saved_address_replay_locator(p_change,c.command_type,c.idempotency_key,c.created_at)<>ALL(manifest.address_replays)
              OR c.command_type='QUOTE' AND c.response_payload->>'id'=ANY(manifest.quote_ids::text[])
                AND commerce.saved_address_replay_locator(p_change,c.command_type,c.idempotency_key,c.created_at)<>ALL(manifest.quote_replays)
              OR commerce.saved_address_replay_locator(p_change,c.command_type,c.idempotency_key,c.created_at)
                =ANY(manifest.address_replays||manifest.quote_replays)
                AND (NOT isfinite(c.created_at) OR c.created_at>cutoff
                    OR c.address_replay_retired_at IS NOT NULL AND c.address_replay_retired_at<>receipt.erased_at
                    OR c.command_type='QUOTE' AND NOT EXISTS (SELECT 1 FROM commerce.checkout_quotes q
                        WHERE q.id=ANY(manifest.quote_ids) AND q.id::text=c.response_payload->>'id'
                          AND q.tenant_id=p_tenant AND q.country=p_country AND q.customer_identity_id=p_subject
                          AND q.snapshot-'address'=c.response_payload-'address'
                          AND (c.address_replay_retired_at IS NOT NULL
                              OR commerce.saved_address_quote_can_redact(c.response_payload,q.id,cutoff))))))
      THEN RETURN 'BLOCKED'; END IF;

    PERFORM 1 FROM commerce.customer_addresses WHERE id=ANY(manifest.address_ids) FOR UPDATE NOWAIT;
    PERFORM 1 FROM commerce.checkout_quotes WHERE id=ANY(manifest.quote_ids) FOR UPDATE NOWAIT;
    PERFORM 1 FROM commerce.checkout_commands
        WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=p_subject
          AND command_type IN ('ADDRESS_CREATE','ADDRESS_UPDATE','QUOTE')
          AND commerce.saved_address_replay_locator(p_change,command_type,idempotency_key,created_at)=ANY(manifest.address_replays||manifest.quote_replays)
        FOR UPDATE NOWAIT;

    DELETE FROM commerce.customer_addresses WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=p_subject
        AND id=ANY(manifest.address_ids);
    UPDATE commerce.checkout_quotes SET snapshot=snapshot-'address',address_retired_at=receipt.erased_at
        WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=p_subject AND id=ANY(manifest.quote_ids)
          AND address_retired_at IS NULL;
    UPDATE commerce.checkout_commands SET response_payload=CASE WHEN command_type='QUOTE' THEN response_payload-'address' ELSE '{}'::jsonb END,
        request_fingerprint=repeat('0',64),address_replay_retired_at=receipt.erased_at
        WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=p_subject AND address_replay_retired_at IS NULL
          AND (command_type IN ('ADDRESS_CREATE','ADDRESS_UPDATE') AND commerce.saved_address_replay_locator(p_change,command_type,idempotency_key,created_at)=ANY(manifest.address_replays)
            OR command_type='QUOTE' AND response_payload->>'id'=ANY(manifest.quote_ids::text[])
                AND commerce.saved_address_replay_locator(p_change,command_type,idempotency_key,created_at)=ANY(manifest.quote_replays));
    IF EXISTS (SELECT 1 FROM commerce.checkout_commands
        WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=p_subject AND address_replay_retired_at IS NULL
          AND command_type IN ('ADDRESS_CREATE','ADDRESS_UPDATE','QUOTE')
          AND commerce.saved_address_replay_locator(p_change,command_type,idempotency_key,created_at)=ANY(manifest.address_replays||manifest.quote_replays))
        THEN RAISE EXCEPTION 'saved address restore found an inconsistent retired replay'; END IF;
    RETURN 'VERIFIED';
EXCEPTION WHEN lock_not_available THEN RETURN 'BLOCKED';
END $$;
REVOKE ALL ON FUNCTION commerce.reapply_restored_saved_address_erasure(uuid,text,uuid,text) FROM PUBLIC;
RESET ROLE;
