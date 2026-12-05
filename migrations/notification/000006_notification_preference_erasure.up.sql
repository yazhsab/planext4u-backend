SET ROLE planext4u_notification_owner;

CREATE TABLE notification.preference_erasure_receipts (
    tenant_id uuid NOT NULL,
    subject_id text NOT NULL CHECK (subject_id ~ '^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$'),
    change_id text NOT NULL UNIQUE CHECK (change_id ~ '^change-[a-f0-9]{64}$'),
    policy_revision bigint NOT NULL CHECK (policy_revision>0),
    evidence_id uuid NOT NULL,
    removed_count integer NOT NULL CHECK (removed_count BETWEEN 0 AND 12),
    erased_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (tenant_id,subject_id)
);
REVOKE ALL ON notification.preference_erasure_receipts FROM PUBLIC;

CREATE FUNCTION notification.protect_preference_erasure_receipt()
RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
    RAISE EXCEPTION 'preference erasure receipts are immutable';
END $$;
REVOKE ALL ON FUNCTION notification.protect_preference_erasure_receipt() FROM PUBLIC;
CREATE TRIGGER preference_erasure_receipt_immutable BEFORE UPDATE OR DELETE ON notification.preference_erasure_receipts
FOR EACH ROW EXECUTE FUNCTION notification.protect_preference_erasure_receipt();
CREATE TRIGGER preference_erasure_receipt_no_truncate BEFORE TRUNCATE ON notification.preference_erasure_receipts
FOR EACH STATEMENT EXECUTE FUNCTION notification.protect_preference_erasure_receipt();

CREATE FUNCTION notification.preference_erased(p_tenant uuid, p_subject text)
RETURNS boolean LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT EXISTS (SELECT 1 FROM notification.preference_erasure_receipts WHERE tenant_id=p_tenant AND subject_id=p_subject);
$$;
REVOKE ALL ON FUNCTION notification.preference_erased(uuid,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION notification.preference_erased(uuid,text) TO planext4u_notification_runtime;

CREATE FUNCTION notification.prevent_erased_preference_write()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
	IF current_setting('transaction_isolation') <> 'read committed' THEN
	    RAISE SQLSTATE 'P4E01' USING MESSAGE='preference update requires current authority';
	END IF;
    IF TG_OP='UPDATE' AND (OLD.tenant_id,OLD.subject_id) IS DISTINCT FROM (NEW.tenant_id,NEW.subject_id) THEN
        RAISE EXCEPTION 'preference ownership is immutable';
    END IF;
    -- UPDATE may already hold a row lock. Fail rather than wait behind an
    -- erasure transaction that will need that same row.
    IF NOT pg_try_advisory_xact_lock(hashtextextended('notification-preferences:'||NEW.tenant_id::text||':'||NEW.subject_id,0)) THEN
        RAISE SQLSTATE 'P4E01' USING MESSAGE='preference update must retry';
    END IF;
    IF notification.preference_erased(NEW.tenant_id,NEW.subject_id) THEN
        RAISE SQLSTATE 'P4E01' USING MESSAGE='preference update is unavailable';
    END IF;
    RETURN NEW;
END $$;
REVOKE ALL ON FUNCTION notification.prevent_erased_preference_write() FROM PUBLIC;
CREATE TRIGGER protect_erased_preference BEFORE INSERT OR UPDATE ON notification.preferences
FOR EACH ROW EXECUTE FUNCTION notification.prevent_erased_preference_write();

CREATE FUNCTION notification.execute_preference_erasure(p_tenant uuid,p_subject text,p_change text,p_revision bigint,p_evidence uuid,p_catalog text)
RETURNS text LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE n integer;
BEGIN
    IF current_setting('transaction_isolation') <> 'read committed' OR p_tenant IS NULL OR p_subject IS NULL
        OR p_subject !~ '^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$' OR p_change IS NULL OR p_change !~ '^change-[a-f0-9]{64}$'
        OR p_revision IS NULL OR p_revision<=0 OR p_evidence IS NULL OR p_catalog IS NULL OR p_catalog !~ '^[a-f0-9]{64}$' THEN RETURN 'BLOCKED'; END IF;
    IF NOT admin.notification_preference_erasure_approved(p_tenant,p_subject,p_change,p_revision,p_evidence)
        OR NOT configuration.notification_preference_erasure_allowed(p_tenant,p_subject,p_revision,p_evidence,p_catalog)
        OR NOT identity.notification_preference_erasure_subject_effective(p_tenant,p_subject) THEN RETURN 'BLOCKED'; END IF;
    PERFORM pg_advisory_xact_lock(hashtextextended('notification-preferences:'||p_tenant::text||':'||p_subject,0));
    IF notification.preference_erased(p_tenant,p_subject) THEN RETURN 'ALREADY_ERASED'; END IF;
    DELETE FROM notification.preferences WHERE tenant_id=p_tenant AND subject_id=p_subject;
    GET DIAGNOSTICS n = ROW_COUNT;
    INSERT INTO notification.preference_erasure_receipts (tenant_id,subject_id,change_id,policy_revision,evidence_id,removed_count)
    VALUES (p_tenant,p_subject,p_change,p_revision,p_evidence,n);
    RETURN 'ERASED';
END $$;
REVOKE ALL ON FUNCTION notification.execute_preference_erasure(uuid,text,text,bigint,uuid,text) FROM PUBLIC;
GRANT USAGE ON SCHEMA notification TO planext4u_admin_runtime;
GRANT EXECUTE ON FUNCTION notification.execute_preference_erasure(uuid,text,text,bigint,uuid,text) TO planext4u_admin_runtime;

CREATE FUNCTION notification.preference_erasure_ready()
RETURNS boolean LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT COALESCE(has_function_privilege(current_user,to_regprocedure('admin.notification_preference_erasure_approved(uuid,text,text,bigint,uuid)'),'EXECUTE'),false)
       AND COALESCE(has_function_privilege(current_user,to_regprocedure('configuration.notification_preference_erasure_allowed(uuid,text,bigint,uuid,text)'),'EXECUTE'),false)
       AND COALESCE(has_function_privilege(current_user,to_regprocedure('identity.notification_preference_erasure_subject_effective(uuid,text)'),'EXECUTE'),false);
$$;
REVOKE ALL ON FUNCTION notification.preference_erasure_ready() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION notification.preference_erasure_ready() TO planext4u_admin_runtime;

-- Offline restore reconciliation is owner-only. It cannot create or amend
-- evidence and requires an exact retained receipt before reapplying a purge.
CREATE FUNCTION notification.reapply_restored_preference_erasure(p_tenant uuid,p_subject text,p_change text)
RETURNS integer LANGUAGE plpgsql VOLATILE SET search_path=pg_catalog AS $$
DECLARE n integer;
BEGIN
    IF current_setting('transaction_isolation') <> 'read committed' OR p_tenant IS NULL OR p_subject IS NULL OR p_change IS NULL THEN
        RAISE EXCEPTION 'restore reconciliation requires an exact erasure receipt';
    END IF;
    PERFORM pg_advisory_xact_lock(hashtextextended('notification-preferences:'||p_tenant::text||':'||p_subject,0));
    IF NOT EXISTS (SELECT 1 FROM notification.preference_erasure_receipts WHERE tenant_id=p_tenant AND subject_id=p_subject AND change_id=p_change) THEN
        RAISE EXCEPTION 'restore reconciliation requires an exact erasure receipt';
    END IF;
    DELETE FROM notification.preferences WHERE tenant_id=p_tenant AND subject_id=p_subject;
    GET DIAGNOSTICS n = ROW_COUNT;
    RETURN n;
END $$;
REVOKE ALL ON FUNCTION notification.reapply_restored_preference_erasure(uuid,text,text) FROM PUBLIC;
RESET ROLE;
