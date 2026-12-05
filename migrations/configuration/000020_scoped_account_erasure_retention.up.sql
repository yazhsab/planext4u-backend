SET ROLE planext4u_configuration_owner;

CREATE FUNCTION configuration.scoped_account_erasure_retention_days(
    p_tenant uuid, p_country text, p_subject text, p_revision bigint,
    p_evidence uuid, p_catalog text, p_field text
) RETURNS integer LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE retention text;
BEGIN
    IF current_setting('transaction_isolation') <> 'read committed' OR p_tenant IS NULL OR p_subject IS NULL
        OR p_country IS NULL OR p_country NOT IN ('IN','NG') OR p_revision IS NULL OR p_revision<=0
        OR p_evidence IS NULL OR p_catalog IS NULL OR p_catalog !~ '^[0-9a-f]{64}$'
        OR p_field IS NULL OR p_field NOT IN ('transaction.saved_addresses','media.private_assets') THEN RETURN NULL; END IF;
    PERFORM pg_advisory_xact_lock_shared(hashtextextended('erasure-registry:'||p_tenant::text,0));
    SELECT r.value->>'retention_days' INTO retention
    FROM configuration.erasure_registry_heads h
    JOIN configuration.erasure_registry_versions v USING (tenant_id,jurisdiction,kind,entity_id,revision)
    CROSS JOIN LATERAL jsonb_array_elements(v.terms->'rules') r(value)
    WHERE h.tenant_id=p_tenant AND h.jurisdiction=p_country AND h.kind='POLICY' AND h.entity_id='account-erasure'
      AND h.revision=p_revision AND v.active AND v.evidence_id=p_evidence::text
      AND v.terms->>'catalog_fingerprint'=p_catalog AND r.value->>'field_id'=p_field
      AND r.value->>'trigger'='EFFECTIVE_ACCOUNT_DELETION' AND r.value->>'decision'='ERASE'
      AND jsonb_typeof(r.value->'retention_days')='number';
    IF retention IS NULL OR retention !~ '^(0|[1-9][0-9]{0,4})$' OR retention::integer>36500 THEN RETURN NULL; END IF;
    IF NOT EXISTS (
        SELECT 1 FROM configuration.erasure_registry_heads h
        JOIN configuration.erasure_registry_versions v USING (tenant_id,jurisdiction,kind,entity_id,revision)
        WHERE h.tenant_id=p_tenant AND h.jurisdiction=p_country AND h.kind='EVIDENCE' AND h.entity_id=p_evidence::text AND v.active
    ) OR EXISTS (
        SELECT 1 FROM configuration.erasure_registry_heads h
        JOIN configuration.erasure_registry_versions v USING (tenant_id,jurisdiction,kind,entity_id,revision)
        WHERE h.tenant_id=p_tenant AND h.kind='HOLD' AND v.active AND v.subject_id=p_subject
          AND ((h.jurisdiction=p_country AND v.field_id IN ('*',p_field)) OR (h.jurisdiction='GLOBAL' AND v.field_id='*'))
    ) THEN RETURN NULL; END IF;
    RETURN retention::integer;
END $$;
REVOKE ALL ON FUNCTION configuration.scoped_account_erasure_retention_days(uuid,text,text,bigint,uuid,text,text) FROM PUBLIC;
GRANT USAGE ON SCHEMA configuration TO planext4u_commerce_owner, planext4u_media_owner;
GRANT EXECUTE ON FUNCTION configuration.scoped_account_erasure_retention_days(uuid,text,text,bigint,uuid,text,text) TO planext4u_commerce_owner, planext4u_media_owner;

CREATE FUNCTION configuration.saved_address_geography_retained(p_tenant uuid,p_country text,p_subject uuid,p_addresses uuid[])
RETURNS boolean LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT p_tenant IS NULL OR p_country IS NULL OR p_country NOT IN ('IN','NG') OR p_subject IS NULL
      OR p_addresses IS NULL OR cardinality(p_addresses)>250
      OR EXISTS (SELECT 1 FROM configuration.delivery_geographic_locations
          WHERE tenant_id=p_tenant AND country=p_country AND (customer_id=p_subject OR address_id=ANY(p_addresses)))
      OR EXISTS (SELECT 1 FROM configuration.commercial_geo_history
          WHERE tenant_id=p_tenant AND country=p_country AND entity_kind='DELIVERY'
            AND (entity_id=ANY(p_addresses) OR snapshot->>'customer_id'=p_subject::text))
      OR EXISTS (SELECT 1 FROM configuration.commercial_geo_commands
          WHERE tenant_id=p_tenant AND country=p_country AND action IN ('ATTEST_DELIVERY_LOCATION','REVOKE_DELIVERY_LOCATION')
            AND (target_id=ANY(p_addresses) OR payload->>'customer_id'=p_subject::text));
$$;
REVOKE ALL ON FUNCTION configuration.saved_address_geography_retained(uuid,text,uuid,uuid[]) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION configuration.saved_address_geography_retained(uuid,text,uuid,uuid[]) TO planext4u_commerce_owner;
RESET ROLE;
