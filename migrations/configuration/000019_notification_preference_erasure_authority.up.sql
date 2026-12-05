SET ROLE planext4u_configuration_owner;

CREATE FUNCTION configuration.notification_preference_erasure_allowed(p_tenant uuid, p_subject text, p_revision bigint, p_evidence uuid, p_catalog text)
RETURNS boolean LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF current_setting('transaction_isolation') <> 'read committed' OR p_tenant IS NULL OR p_subject IS NULL
        OR p_revision IS NULL OR p_revision <= 0 OR p_evidence IS NULL OR p_catalog IS NULL THEN RETURN false; END IF;
    PERFORM pg_advisory_xact_lock_shared(hashtextextended('erasure-registry:' || p_tenant::text, 0));
    RETURN EXISTS (
        SELECT 1 FROM configuration.erasure_registry_heads h
        JOIN configuration.erasure_registry_versions v USING (tenant_id,jurisdiction,kind,entity_id,revision)
        WHERE h.tenant_id=p_tenant AND h.jurisdiction='GLOBAL' AND h.kind='POLICY' AND h.entity_id='account-erasure'
        AND h.revision=p_revision AND v.active AND v.evidence_id=p_evidence::text
        AND v.terms->>'catalog_fingerprint'=p_catalog
        AND v.terms->'rules' @> '[{"field_id":"notification.preferences","trigger":"EFFECTIVE_ACCOUNT_DELETION","decision":"ERASE"}]'::jsonb
    ) AND EXISTS (
        SELECT 1 FROM configuration.erasure_registry_heads h
        JOIN configuration.erasure_registry_versions v USING (tenant_id,jurisdiction,kind,entity_id,revision)
        WHERE h.tenant_id=p_tenant AND h.jurisdiction='GLOBAL' AND h.kind='EVIDENCE' AND h.entity_id=p_evidence::text AND v.active
    ) AND NOT EXISTS (
        SELECT 1 FROM configuration.erasure_registry_heads h
        JOIN configuration.erasure_registry_versions v USING (tenant_id,jurisdiction,kind,entity_id,revision)
        WHERE h.tenant_id=p_tenant AND h.kind='HOLD' AND v.active AND v.subject_id=p_subject
        AND (v.field_id='*' OR h.jurisdiction='GLOBAL' AND v.field_id='notification.preferences')
    );
END $$;
REVOKE ALL ON FUNCTION configuration.notification_preference_erasure_allowed(uuid,text,bigint,uuid,text) FROM PUBLIC;
GRANT USAGE ON SCHEMA configuration TO planext4u_notification_owner;
GRANT EXECUTE ON FUNCTION configuration.notification_preference_erasure_allowed(uuid,text,bigint,uuid,text) TO planext4u_notification_owner;
RESET ROLE;
