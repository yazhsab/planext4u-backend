SET ROLE planext4u_configuration_owner;

CREATE FUNCTION configuration.notification_marketing_policy(p_tenant uuid, p_country text)
RETURNS text LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
    SELECT CASE WHEN count(*) = 1 THEN min(policy.value->>'policy_version') FILTER (
        WHERE policy.value->'required' = 'false'::jsonb
          AND jsonb_typeof(policy.value->'policy_version') = 'string'
          AND policy.value->>'policy_version' ~ '^[A-Za-z0-9._:-]{1,64}$')
        END
    FROM configuration.snapshots s
    CROSS JOIN LATERAL jsonb_array_elements(
        CASE WHEN jsonb_typeof(s.document->'consent_policies') = 'array'
            THEN s.document->'consent_policies' ELSE '[]'::jsonb END
    ) policy
    WHERE p_country IN ('IN', 'NG') AND s.tenant_id = p_tenant AND s.country = p_country
      AND s.document->>'tenant_id' = p_tenant::text AND s.document->>'country' = p_country
      AND s.published_at <= clock_timestamp() AND policy.value->>'purpose' = 'MARKETING'
$$;
REVOKE ALL ON FUNCTION configuration.notification_marketing_policy(uuid,text) FROM PUBLIC;
GRANT USAGE ON SCHEMA configuration TO planext4u_identity_owner;
GRANT EXECUTE ON FUNCTION configuration.notification_marketing_policy(uuid,text) TO planext4u_identity_owner;

RESET ROLE;
