SET ROLE planext4u_identity_owner;

CREATE FUNCTION identity.notification_marketing_consent(p_tenant text, p_country text, p_subject text)
RETURNS boolean LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
DECLARE current_policy text;
BEGIN
    IF current_setting('transaction_isolation') <> 'read committed'
       OR p_tenant IS NULL OR p_tenant !~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
       OR p_country IS NULL OR p_country NOT IN ('IN', 'NG') OR p_subject IS NULL THEN
        RETURN false;
    END IF;
    -- Consent and published configuration writers acquire the exclusive form of
    -- this lock. The caller keeps the shared lock through sending.
    PERFORM pg_advisory_xact_lock_shared(hashtextextended('commercialgeo:' || p_tenant, 0));
    current_policy := configuration.notification_marketing_policy(p_tenant::uuid, p_country);
    IF current_policy IS NULL OR NOT identity.notification_subject_is_contactable(p_tenant, p_country, p_subject) THEN
        RETURN false;
    END IF;
    RETURN COALESCE((
        SELECT c.granted AND c.policy_version = current_policy AND c.recorded_at <= clock_timestamp()
        FROM identity.consent_evidence c WHERE c.identity_id = p_subject AND c.purpose = 'MARKETING'
        ORDER BY c.version DESC LIMIT 1
    ), false);
END
$$;
REVOKE ALL ON FUNCTION identity.notification_marketing_consent(text,text,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION identity.notification_marketing_consent(text,text,text) TO planext4u_notification_runtime;

RESET ROLE;
