SET ROLE planext4u_identity_owner;

CREATE FUNCTION identity.notification_preference_erasure_subject_effective(p_tenant uuid, p_subject text)
RETURNS boolean LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF current_setting('transaction_isolation') <> 'read committed' OR p_tenant IS NULL OR p_subject IS NULL THEN RETURN false; END IF;
    -- Request/cancellation and authority mutations serialize on this lock.
    PERFORM pg_advisory_xact_lock_shared(hashtextextended('commercialgeo:' || p_tenant::text, 0));
    RETURN EXISTS (SELECT 1 FROM identity.identities i
        JOIN identity.account_deletion_requests d ON d.identity_id=i.id
        WHERE i.tenant_id=p_tenant::text AND i.id=p_subject AND d.status IN ('SCHEDULED','COMPLETED')
        AND d.effective_at<=clock_timestamp());
END $$;
REVOKE ALL ON FUNCTION identity.notification_preference_erasure_subject_effective(uuid,text) FROM PUBLIC;
GRANT USAGE ON SCHEMA identity TO planext4u_notification_owner;
GRANT EXECUTE ON FUNCTION identity.notification_preference_erasure_subject_effective(uuid,text) TO planext4u_notification_owner;
RESET ROLE;
