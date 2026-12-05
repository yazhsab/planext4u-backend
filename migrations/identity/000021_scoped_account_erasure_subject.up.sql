SET ROLE planext4u_identity_owner;

CREATE INDEX account_export_unretired_for_erasure ON identity.account_export_jobs (tenant_id,identity_id)
    WHERE artifact_cleaned_at IS NULL;

CREATE FUNCTION identity.scoped_account_erasure_subject_effective(p_tenant uuid,p_subject text)
RETURNS boolean LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF current_setting('transaction_isolation') <> 'read committed' OR p_tenant IS NULL OR p_subject IS NULL THEN RETURN false; END IF;
    PERFORM pg_advisory_xact_lock_shared(hashtextextended('commercialgeo:'||p_tenant::text,0));
    RETURN EXISTS (SELECT 1 FROM identity.identities i
        JOIN identity.account_deletion_requests d ON d.identity_id=i.id
        WHERE i.tenant_id=p_tenant::text AND i.id=p_subject AND d.status IN ('SCHEDULED','COMPLETED')
          AND d.effective_at<=clock_timestamp())
      AND NOT EXISTS (SELECT 1 FROM identity.account_export_jobs j
          WHERE j.tenant_id=p_tenant::text AND j.identity_id=p_subject AND j.artifact_cleaned_at IS NULL
            AND (j.artifact IS NOT NULL OR j.status IN ('QUEUED','RUNNING','RETRY_WAIT','AUTH_REQUIRED','READY')));
END $$;
REVOKE ALL ON FUNCTION identity.scoped_account_erasure_subject_effective(uuid,text) FROM PUBLIC;
GRANT USAGE ON SCHEMA identity TO planext4u_commerce_owner, planext4u_media_owner;
GRANT EXECUTE ON FUNCTION identity.scoped_account_erasure_subject_effective(uuid,text) TO planext4u_commerce_owner, planext4u_media_owner;
RESET ROLE;
