SET ROLE planext4u_fulfillment_owner;

-- Normalize only the UUID spellings accepted by existing onboarding writers.
-- NULL means the owner cannot prove the contents of a document array.
CREATE FUNCTION fulfillment.private_identity_document_ids(p_documents jsonb)
RETURNS uuid[] LANGUAGE plpgsql IMMUTABLE SET search_path=pg_catalog AS $$
DECLARE
    refs uuid[]:=ARRAY[]::uuid[];
    document jsonb;
    value text;
BEGIN
    IF p_documents IS NULL OR p_documents='null'::jsonb THEN RETURN refs; END IF;
    IF jsonb_typeof(p_documents)<>'array' THEN RETURN NULL; END IF;
    IF jsonb_array_length(p_documents)>64 THEN RETURN NULL; END IF;
    FOR document IN SELECT item FROM jsonb_array_elements(p_documents) AS entry(item)
    LOOP
        IF jsonb_typeof(document)<>'object' OR jsonb_typeof(document->'asset_id') IS DISTINCT FROM 'string'
        THEN RETURN NULL; END IF;
        value:=lower(regexp_replace(document->>'asset_id','^[[:space:]]+|[[:space:]]+$','','g'));
        IF octet_length(value)=45 AND left(value,9)='urn:uuid:' THEN value:=substr(value,10);
        ELSIF octet_length(value)=38 THEN value:=substr(value,2,36);
        END IF;
        IF value !~ '^[a-f0-9]{32}$'
           AND value !~ '^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$'
        THEN RETURN NULL; END IF;
        IF value::uuid='00000000-0000-0000-0000-000000000000'::uuid THEN RETURN NULL; END IF;
        refs:=array_append(refs,value::uuid);
    END LOOP;
    RETURN refs;
END $$;
REVOKE ALL ON FUNCTION fulfillment.private_identity_document_ids(jsonb) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION fulfillment.private_identity_document_ids(jsonb) TO planext4u_fulfillment_runtime;

CREATE INDEX private_identity_live_asset_ids ON fulfillment.rider_profiles
    USING gin (fulfillment.private_identity_document_ids(documents));
CREATE INDEX private_identity_live_unknown ON fulfillment.rider_profiles(tenant_id)
    WHERE fulfillment.private_identity_document_ids(documents) IS NULL;
CREATE INDEX private_identity_replay_asset_ids ON fulfillment.idempotency_records
    USING gin (fulfillment.private_identity_document_ids(response_payload->'documents'))
    WHERE response_payload?'documents';
CREATE INDEX private_identity_replay_unknown ON fulfillment.idempotency_records(tenant_id)
    WHERE response_payload?'documents' AND fulfillment.private_identity_document_ids(response_payload->'documents') IS NULL;

-- Scope is established by Media's globally unique asset UUID and scoped
-- request. An exact reference anywhere, including a foreign or historical
-- row, blocks erasure. Roles outside the Media owner get no read access.
CREATE FUNCTION fulfillment.private_identity_document_referenced(p_asset uuid)
RETURNS boolean LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF p_asset IS NULL OR p_asset='00000000-0000-0000-0000-000000000000'::uuid
       OR current_setting('transaction_isolation')<>'read committed'
    THEN RETURN true; END IF;
    IF NOT pg_try_advisory_xact_lock(hashtextextended('media-private-identity-reference:'||p_asset::text,0))
    THEN RETURN true; END IF;
    RETURN EXISTS (SELECT 1 FROM fulfillment.rider_profiles r
            WHERE fulfillment.private_identity_document_ids(r.documents) @> ARRAY[p_asset])
        OR EXISTS (SELECT 1 FROM fulfillment.rider_profiles r
            WHERE fulfillment.private_identity_document_ids(r.documents) IS NULL)
        OR EXISTS (SELECT 1 FROM fulfillment.idempotency_records r
            WHERE r.response_payload?'documents'
              AND fulfillment.private_identity_document_ids(r.response_payload->'documents') @> ARRAY[p_asset])
        OR EXISTS (SELECT 1 FROM fulfillment.idempotency_records r
            WHERE r.response_payload?'documents'
              AND fulfillment.private_identity_document_ids(r.response_payload->'documents') IS NULL);
END $$;
REVOKE ALL ON FUNCTION fulfillment.private_identity_document_referenced(uuid) FROM PUBLIC;
GRANT USAGE ON SCHEMA fulfillment TO planext4u_media_owner;
GRANT EXECUTE ON FUNCTION fulfillment.private_identity_document_referenced(uuid) TO planext4u_media_owner;

CREATE FUNCTION fulfillment.guard_private_identity_document_references(p_old uuid[],p_new uuid[])
RETURNS void LANGUAGE plpgsql VOLATILE SET search_path=pg_catalog AS $$
DECLARE
    asset uuid;
    guard_installed boolean;
BEGIN
    IF p_new IS NULL THEN
        RAISE check_violation USING MESSAGE='identity document references cannot be verified';
    END IF;
    FOR asset IN SELECT DISTINCT ref FROM unnest(COALESCE(p_old,ARRAY[]::uuid[])||p_new) AS refs(ref) ORDER BY ref
    LOOP
        IF asset IS NULL OR asset='00000000-0000-0000-0000-000000000000'::uuid THEN
            RAISE check_violation USING MESSAGE='identity document references cannot be verified';
        END IF;
        IF NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-private-identity-reference:'||asset::text,0)) THEN
            RAISE serialization_failure USING MESSAGE='identity document reference is busy';
        END IF;
    END LOOP;
    IF cardinality(p_new)>0 THEN
        -- Catalog resolution sees the active guard even for a source command
        -- that established a repeatable snapshot before the ordered install.
        BEGIN
            guard_installed:=to_regclass('media.private_identity_document_reference_guard_installed') IS NOT NULL;
        EXCEPTION WHEN insufficient_privilege THEN
            SELECT EXISTS (SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
                WHERE n.nspname='media' AND c.relname='private_identity_document_reference_guard_installed')
            INTO guard_installed;
            IF guard_installed THEN
                RAISE check_violation USING MESSAGE='identity document reference authority unavailable';
            END IF;
        END;
    END IF;
    FOR asset IN SELECT DISTINCT ref FROM unnest(p_new) AS refs(ref) ORDER BY ref
    LOOP
        IF guard_installed THEN
            IF NOT COALESCE(has_function_privilege(
                to_regprocedure('media.private_identity_document_reference_allowed(uuid)'),'EXECUTE'),false)
            THEN RAISE check_violation USING MESSAGE='identity document reference authority unavailable'; END IF;
            IF media.private_identity_document_reference_allowed(asset) IS DISTINCT FROM true THEN
                RAISE check_violation USING MESSAGE='identity document reference unavailable';
            END IF;
        END IF;
    END LOOP;
END $$;
REVOKE ALL ON FUNCTION fulfillment.guard_private_identity_document_references(uuid[],uuid[]) FROM PUBLIC;

CREATE FUNCTION fulfillment.protect_private_identity_document_references()
RETURNS trigger LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    old_refs uuid[]:=ARRAY[]::uuid[];
    new_refs uuid[]:=ARRAY[]::uuid[];
BEGIN
    IF TG_TABLE_NAME='rider_profiles' THEN
        IF TG_OP<>'INSERT' THEN old_refs:=fulfillment.private_identity_document_ids(OLD.documents); END IF;
        IF TG_OP<>'DELETE' THEN new_refs:=fulfillment.private_identity_document_ids(NEW.documents); END IF;
    ELSE
        IF TG_OP<>'INSERT' THEN old_refs:=fulfillment.private_identity_document_ids(OLD.response_payload->'documents'); END IF;
        IF TG_OP<>'DELETE' THEN new_refs:=fulfillment.private_identity_document_ids(NEW.response_payload->'documents'); END IF;
    END IF;
    PERFORM fulfillment.guard_private_identity_document_references(old_refs,new_refs);
    IF TG_OP='DELETE' THEN RETURN OLD; END IF;
    RETURN NEW;
END $$;
REVOKE ALL ON FUNCTION fulfillment.protect_private_identity_document_references() FROM PUBLIC;
CREATE TRIGGER protect_private_identity_live_documents
    BEFORE INSERT OR UPDATE OF documents OR DELETE ON fulfillment.rider_profiles
    FOR EACH ROW EXECUTE FUNCTION fulfillment.protect_private_identity_document_references();
CREATE TRIGGER protect_private_identity_replayed_documents
    BEFORE INSERT OR UPDATE OF response_payload OR DELETE ON fulfillment.idempotency_records
    FOR EACH ROW EXECUTE FUNCTION fulfillment.protect_private_identity_document_references();

RESET ROLE;
