SET ROLE planext4u_notification_owner;

-- The historical owner entry point remains for retained history; ordinary
-- Admin execution must use the explicit India approval contract.
REVOKE EXECUTE ON FUNCTION notification.execute_preference_erasure(uuid,text,text,bigint,uuid,text) FROM planext4u_admin_runtime;

CREATE FUNCTION notification.execute_india_preference_erasure(p_tenant uuid,p_subject text,p_change text,p_revision bigint,p_evidence uuid,p_catalog text)
RETURNS text LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE n integer;
BEGIN
    IF current_setting('transaction_isolation') <> 'read committed' OR p_tenant IS NULL OR p_subject IS NULL
        OR p_subject !~ '^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$' OR p_change IS NULL OR p_change !~ '^change-[a-f0-9]{64}$'
        OR p_revision IS NULL OR p_revision<=0 OR p_evidence IS NULL OR p_catalog IS NULL OR p_catalog !~ '^[a-f0-9]{64}$' THEN RETURN 'BLOCKED'; END IF;
    IF NOT admin.india_notification_preference_erasure_approved(p_tenant,p_subject,p_change,p_revision,p_evidence)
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
REVOKE ALL ON FUNCTION notification.execute_india_preference_erasure(uuid,text,text,bigint,uuid,text) FROM PUBLIC;
GRANT USAGE ON SCHEMA notification TO planext4u_admin_runtime;
GRANT EXECUTE ON FUNCTION notification.execute_india_preference_erasure(uuid,text,text,bigint,uuid,text) TO planext4u_admin_runtime;

CREATE FUNCTION notification.india_preference_erasure_ready()
RETURNS boolean LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
 SELECT COALESCE(has_function_privilege(current_user,to_regprocedure('admin.india_notification_preference_erasure_approved(uuid,text,text,bigint,uuid)'),'EXECUTE'),false)
 AND COALESCE(has_function_privilege(current_user,to_regprocedure('configuration.notification_preference_erasure_allowed(uuid,text,bigint,uuid,text)'),'EXECUTE'),false)
 AND COALESCE(has_function_privilege(current_user,to_regprocedure('identity.notification_preference_erasure_subject_effective(uuid,text)'),'EXECUTE'),false)
 AND has_function_privilege('planext4u_admin_runtime','notification.execute_india_preference_erasure(uuid,text,text,bigint,uuid,text)','EXECUTE')
 AND NOT has_function_privilege('planext4u_admin_runtime','notification.execute_preference_erasure(uuid,text,text,bigint,uuid,text)','EXECUTE');
$$;
REVOKE ALL ON FUNCTION notification.india_preference_erasure_ready() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION notification.india_preference_erasure_ready() TO planext4u_admin_runtime;
RESET ROLE;
