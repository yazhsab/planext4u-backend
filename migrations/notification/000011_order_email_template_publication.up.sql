SET ROLE planext4u_notification_owner;

CREATE TABLE notification.order_email_publications (
    tenant_id uuid NOT NULL,
    version bigint NOT NULL CHECK (version BETWEEN 1 AND 1000000),
    change_id text NOT NULL UNIQUE,
    PRIMARY KEY (tenant_id, version)
);
REVOKE ALL ON notification.order_email_publications FROM PUBLIC;
GRANT SELECT ON notification.order_email_publications TO planext4u_notification_runtime;

CREATE FUNCTION notification.publish_order_confirmation(
    p_tenant uuid, p_country text, p_change_id text, p_requester uuid, p_approver uuid
) RETURNS text
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    current_version bigint;
    new_version bigint;
    literal_content text;
    approved jsonb;
    expected_version bigint;
    draft_subject text;
    draft_body text;
BEGIN
    approved := admin.approved_order_email_template(p_tenant,p_country,p_change_id,p_requester,p_approver);
    IF approved IS NULL THEN
        RETURN 'FORBIDDEN';
    END IF;
    IF jsonb_typeof(approved) IS DISTINCT FROM 'object'
       OR (SELECT count(*) FROM jsonb_object_keys(approved)) <> 3
       OR jsonb_typeof(approved->'expected_active_version') IS DISTINCT FROM 'number'
       OR approved->>'expected_active_version' !~ '^[0-9]{1,7}$'
       OR jsonb_typeof(approved->'subject') IS DISTINCT FROM 'string'
       OR jsonb_typeof(approved->'body') IS DISTINCT FROM 'string' THEN
        RETURN 'INVALID';
    END IF;
    expected_version := (approved->>'expected_active_version')::bigint;
    draft_subject := approved->>'subject';
    draft_body := approved->>'body';
    IF expected_version NOT BETWEEN 0 AND 1000000
       OR p_change_id !~ '^change-[a-f0-9]{64}$'
       OR octet_length(draft_subject) NOT BETWEEN 1 AND 240
       OR btrim(draft_subject) = '' OR strpos(draft_subject, chr(10)) <> 0 OR strpos(draft_subject, chr(13)) <> 0
       OR draft_body IS NULL OR octet_length(draft_body) NOT BETWEEN 1 AND 8000 OR btrim(draft_body) = ''
       OR strpos(draft_subject || draft_body, '{{order_id}}') = 0 THEN
        RETURN 'INVALID';
    END IF;
    literal_content := replace(draft_subject, '{{order_id}}', '') || chr(10) || replace(draft_body, '{{order_id}}', '');
    IF strpos(literal_content, '{{') <> 0 OR strpos(literal_content, '}}') <> 0
       OR octet_length(replace(draft_subject, '{{order_id}}', '00000000-0000-4000-8000-000000000001')) > 240 THEN
        RETURN 'INVALID';
    END IF;

    PERFORM pg_advisory_xact_lock(hashtextextended('order-email-template:' || p_tenant::text, 0));
    SELECT COALESCE(max(p.version), 0) INTO current_version
      FROM notification.order_email_publications p WHERE p.tenant_id = p_tenant;
    IF current_version <> expected_version THEN
        RETURN 'CONFLICT';
    END IF;
    SELECT COALESCE(max(t.version), 0) + 1 INTO new_version
      FROM notification.templates t
      WHERE t.tenant_id = p_tenant AND t.country = 'IN' AND t.key = 'order-confirmation'
        AND t.locale = 'en' AND t.channel = 'EMAIL';
    IF new_version > 1000000 THEN
        RETURN 'CONFLICT';
    END IF;

    INSERT INTO notification.templates(tenant_id,country,key,version,locale,channel,subject,body,variables,published_at)
      VALUES(p_tenant,'IN','order-confirmation',new_version,'en','EMAIL',draft_subject,draft_body,'["order_id"]',clock_timestamp());
    INSERT INTO notification.order_email_publications(tenant_id,version,change_id)
      VALUES(p_tenant,new_version,p_change_id);
    RETURN 'OK';
END
$$;

CREATE FUNCTION notification.admin_order_confirmation_versions(p_tenant uuid,p_country text,p_before bigint,p_limit integer)
RETURNS TABLE (version bigint, subject text, body text, change_id text, published_at timestamptz)
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
AS $$
    SELECT t.version,t.subject,t.body,p.change_id,t.published_at
    FROM notification.order_email_publications p
    JOIN notification.templates t ON t.tenant_id=p.tenant_id AND t.version=p.version
       AND t.country='IN' AND t.key='order-confirmation' AND t.locale='en' AND t.channel='EMAIL'
    WHERE p_country='IN' AND p_limit BETWEEN 1 AND 21 AND p.tenant_id=p_tenant
      AND (p_before IS NULL OR p.version<p_before)
    ORDER BY p.version DESC
    LIMIT CASE WHEN p_limit BETWEEN 1 AND 21 THEN p_limit ELSE 0 END
$$;

REVOKE ALL ON FUNCTION notification.publish_order_confirmation(uuid,text,text,uuid,uuid) FROM PUBLIC;
REVOKE ALL ON FUNCTION notification.admin_order_confirmation_versions(uuid,text,bigint,integer) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION notification.publish_order_confirmation(uuid,text,text,uuid,uuid) TO planext4u_admin_runtime;
GRANT EXECUTE ON FUNCTION notification.admin_order_confirmation_versions(uuid,text,bigint,integer) TO planext4u_admin_runtime;

RESET ROLE;
