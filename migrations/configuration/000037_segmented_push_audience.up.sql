SET ROLE planext4u_configuration_owner;

CREATE FUNCTION configuration.segmented_push_audience(p_tenant uuid,p_country text,p_group uuid,p_revision bigint,p_generation bigint)
RETURNS text[] LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path=pg_catalog,pg_temp AS $$
    WITH approved AS MATERIALIZED (
        SELECT id FROM configuration.audience_groups
        WHERE p_country='IN' AND tenant_id=p_tenant AND country=p_country AND id=p_group
          AND enabled AND revision=p_revision AND computed_revision=revision
          AND membership_revision=p_generation AND membership_revision>0 AND last_error_code=''
        FOR SHARE
    )
    SELECT ARRAY(SELECT identity_id FROM configuration.audience_members
         WHERE audience_id=p_group AND tenant_id=p_tenant AND country=p_country ORDER BY identity_id LIMIT 50001)
    FROM approved
$$;
REVOKE ALL ON FUNCTION configuration.segmented_push_audience(uuid,text,uuid,bigint,bigint) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION configuration.segmented_push_audience(uuid,text,uuid,bigint,bigint) TO planext4u_notification_owner;

RESET ROLE;
