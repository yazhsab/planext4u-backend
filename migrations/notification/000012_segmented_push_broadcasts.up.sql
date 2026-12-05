SET ROLE planext4u_notification_owner;

CREATE TABLE notification.segmented_push (
    tenant_id uuid NOT NULL, id uuid NOT NULL,
    audience_id uuid NOT NULL, audience_revision bigint NOT NULL, membership_revision bigint NOT NULL,
    member_count integer NOT NULL CHECK(member_count BETWEEN 0 AND 50000),
    change_id text NOT NULL UNIQUE, cancel_change_id text UNIQUE,
    due_at timestamptz NOT NULL, expires_at timestamptz NOT NULL, created_at timestamptz NOT NULL,
    PRIMARY KEY(tenant_id,id),
    CHECK(audience_revision>0 AND membership_revision>0 AND expires_at>due_at)
);
CREATE INDEX segmented_push_history ON notification.segmented_push(tenant_id,created_at DESC,id DESC);
CREATE TABLE notification.segmented_push_targets (
    tenant_id uuid NOT NULL, broadcast_id uuid NOT NULL, endpoint_id text NOT NULL, skipped boolean NOT NULL DEFAULT false,
    delivery_id uuid REFERENCES notification.deliveries(id),
    attempt_after timestamptz NOT NULL,
    PRIMARY KEY(tenant_id,broadcast_id,endpoint_id),
    FOREIGN KEY(tenant_id,broadcast_id) REFERENCES notification.segmented_push(tenant_id,id)
);
CREATE INDEX segmented_push_due_targets ON notification.segmented_push_targets(attempt_after,tenant_id,broadcast_id,endpoint_id)
    WHERE delivery_id IS NULL AND NOT skipped;
CREATE UNIQUE INDEX segmented_push_delivery ON notification.segmented_push_targets(tenant_id,delivery_id)
    WHERE delivery_id IS NOT NULL;
ALTER TABLE notification.deliveries ADD COLUMN segmented_push_dispatched_at timestamptz;

CREATE FUNCTION notification.apply_segmented_push(p_tenant uuid,p_country text,p_change text,p_requester uuid,p_approver uuid)
RETURNS text LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog,pg_temp AS $$
DECLARE
    command jsonb;
    content jsonb;
    broadcast uuid;
    audience uuid;
    members text[];
    revision bigint;
    generation bigint;
    planned_at timestamptz;
    database_now timestamptz;
    inserted integer;
    subject text;
    body text;
BEGIN
    command := admin.approved_segmented_push(p_tenant,p_country,p_change,p_requester,p_approver);
    IF command IS NULL THEN RETURN 'FORBIDDEN'; END IF;
    content := command->'payload';
    IF command->>'target_id' !~ '^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$'
       OR p_change !~ '^change-[a-f0-9]{64}$' OR jsonb_typeof(content) IS DISTINCT FROM 'object'
    THEN RETURN 'INVALID'; END IF;
    broadcast := (command->>'target_id')::uuid;
    IF broadcast='00000000-0000-0000-0000-000000000000' THEN RETURN 'INVALID'; END IF;
    PERFORM pg_advisory_xact_lock(hashtextextended('segmented-push:'||p_tenant::text||':'||broadcast::text,0));
    IF command->>'action'='CANCEL_SEGMENTED_PUSH' THEN
        IF content<>'{}'::jsonb THEN RETURN 'INVALID'; END IF;
        UPDATE notification.segmented_push SET cancel_change_id=p_change
        WHERE tenant_id=p_tenant AND id=broadcast AND cancel_change_id IS NULL;
        IF FOUND THEN RETURN 'OK'; END IF;
        RETURN 'CONFLICT';
    END IF;
    IF (SELECT count(*) FROM jsonb_object_keys(content))<>6
       OR jsonb_typeof(content->'audience_id') IS DISTINCT FROM 'string'
       OR content->>'audience_id' !~ '^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$'
       OR jsonb_typeof(content->'audience_revision') IS DISTINCT FROM 'number'
       OR content->>'audience_revision' !~ '^[1-9][0-9]{0,14}$'
       OR jsonb_typeof(content->'membership_revision') IS DISTINCT FROM 'number'
       OR content->>'membership_revision' !~ '^[1-9][0-9]{0,14}$'
       OR jsonb_typeof(content->'subject') IS DISTINCT FROM 'string'
       OR jsonb_typeof(content->'body') IS DISTINCT FROM 'string'
       OR jsonb_typeof(content->'scheduled_at') IS DISTINCT FROM 'string'
       OR content->>'scheduled_at' !~ '^([0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z|)$'
    THEN RETURN 'INVALID'; END IF;

    subject := content->>'subject';
    body := content->>'body';
    IF octet_length(subject) NOT BETWEEN 1 AND 120 OR octet_length(body) NOT BETWEEN 1 AND 500
       OR btrim(subject)='' OR btrim(body)='' OR subject ~ '[[:cntrl:]]' OR body ~ '[[:cntrl:]]'
       OR strpos(subject||body,'{{')>0 OR strpos(subject||body,'}}')>0 THEN RETURN 'INVALID'; END IF;
    database_now := clock_timestamp();
    IF content->>'scheduled_at'='' THEN
        planned_at := database_now;
    ELSE
        planned_at := (content->>'scheduled_at')::timestamptz;
        IF planned_at<database_now OR planned_at>database_now+interval '14 days' THEN RETURN 'CONFLICT'; END IF;
    END IF;
    audience := (content->>'audience_id')::uuid;
    revision := (content->>'audience_revision')::bigint;
    generation := (content->>'membership_revision')::bigint;
    members := configuration.segmented_push_audience(p_tenant,p_country,audience,revision,generation);
    IF members IS NULL OR cardinality(members)>50000 THEN RETURN 'CONFLICT'; END IF;

    INSERT INTO notification.segmented_push(tenant_id,id,audience_id,audience_revision,membership_revision,member_count,change_id,due_at,expires_at,created_at)
    VALUES(p_tenant,broadcast,audience,revision,generation,cardinality(members),p_change,planned_at,planned_at+interval '1 day',database_now)
    ON CONFLICT DO NOTHING;
    IF NOT FOUND THEN RETURN 'CONFLICT'; END IF;
    INSERT INTO notification.templates(tenant_id,country,key,version,locale,channel,subject,body,variables,published_at)
    VALUES(p_tenant,p_country,'segmented-push-'||broadcast::text,1,'en','PUSH',subject,body,'[]',database_now);
    INSERT INTO notification.segmented_push_targets(tenant_id,broadcast_id,endpoint_id,attempt_after)
    SELECT d.tenant_id,broadcast,d.id,planned_at FROM notification.push_device d
    WHERE d.tenant_id=p_tenant AND d.country=p_country AND d.enabled AND d.subject_id=ANY(members)
    LIMIT 100001;
    GET DIAGNOSTICS inserted = ROW_COUNT;
    IF inserted>100000 THEN RAISE SQLSTATE 'P4001'; END IF;
    RETURN 'OK';
EXCEPTION WHEN SQLSTATE 'P4001' THEN RETURN 'CONFLICT';
WHEN invalid_datetime_format OR datetime_field_overflow THEN
    RETURN 'INVALID';
END
$$;

CREATE FUNCTION notification.admin_segmented_push(p_tenant uuid,p_country text,p_cursor uuid,p_limit integer)
RETURNS TABLE (id uuid,audience_id uuid,audience_revision bigint,membership_revision bigint,member_count integer,
    due_at timestamptz,expires_at timestamptz,created_at timestamptz,cancelled boolean,subject text,body text,
    targets bigint,pending bigint,accepted bigint,suppressed bigint,failed bigint,unknown bigint,stopped bigint)
LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,pg_temp AS $$
    SELECT b.id,b.audience_id,b.audience_revision,b.membership_revision,b.member_count,
       b.due_at,b.expires_at,b.created_at,b.cancel_change_id IS NOT NULL,p.subject,p.body,
       s.targets,s.pending,s.accepted,s.suppressed,s.failed,s.unknown,s.stopped
    FROM (SELECT * FROM notification.segmented_push x WHERE p_country='IN' AND x.tenant_id=p_tenant
            AND (p_cursor IS NULL OR (x.created_at,x.id)<(
                SELECT c.created_at,c.id FROM notification.segmented_push c WHERE c.tenant_id=p_tenant AND c.id=p_cursor))
            ORDER BY x.created_at DESC,x.id DESC
            LIMIT CASE WHEN p_limit BETWEEN 1 AND 21 THEN p_limit ELSE 0 END) b
    JOIN notification.templates p ON p.tenant_id=b.tenant_id AND p.country=p_country
        AND p.key='segmented-push-'||b.id::text AND p.version=1 AND p.locale='en' AND p.channel='PUSH'
    CROSS JOIN LATERAL (
        SELECT count(*) targets,
          count(*) FILTER (WHERE d.status='SENDING' OR (d.id IS NULL OR d.status='QUEUED') AND NOT t.skipped
            AND b.cancel_change_id IS NULL AND b.expires_at>statement_timestamp()) pending,
          count(*) FILTER (WHERE d.status IN ('SENT','DELIVERED')) accepted,
          count(*) FILTER (WHERE t.skipped OR d.status='SUPPRESSED') suppressed,
          count(*) FILTER (WHERE d.status='FAILED' AND d.last_error_code IS DISTINCT FROM 'PROVIDER_RESULT_UNKNOWN') failed,
          count(*) FILTER (WHERE d.status='FAILED' AND d.last_error_code='PROVIDER_RESULT_UNKNOWN') unknown,
          count(*) FILTER (WHERE (d.id IS NULL OR d.status='QUEUED') AND NOT t.skipped
            AND (b.cancel_change_id IS NOT NULL OR b.expires_at<=statement_timestamp())) stopped
        FROM notification.segmented_push_targets t LEFT JOIN notification.deliveries d ON d.id=t.delivery_id AND d.tenant_id=t.tenant_id
        WHERE t.tenant_id=b.tenant_id AND t.broadcast_id=b.id
    ) s ORDER BY b.created_at DESC,b.id DESC
$$;

CREATE FUNCTION notification.mark_segmented_push_dispatch(p_tenant uuid,p_broadcast uuid,p_delivery uuid,p_claim uuid)
RETURNS text LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog,pg_temp AS $$
DECLARE active boolean;
BEGIN
    SELECT b.cancel_change_id IS NULL AND b.due_at<=clock_timestamp() AND b.expires_at>clock_timestamp()
    INTO active FROM notification.segmented_push b
    JOIN notification.segmented_push_targets t ON t.tenant_id=b.tenant_id AND t.broadcast_id=b.id
    JOIN notification.deliveries d ON d.tenant_id=t.tenant_id AND d.id=t.delivery_id
        AND d.recipient_ref=t.endpoint_id
    JOIN notification.push_device e ON e.tenant_id=t.tenant_id AND e.id=t.endpoint_id
        AND e.subject_id=d.subject_id AND e.country='IN' AND e.enabled
    WHERE b.tenant_id=p_tenant AND b.id=p_broadcast AND d.id=p_delivery
        AND d.country='IN' AND d.channel='PUSH' AND d.purpose='MARKETING'
        AND d.template_key='segmented-push-'||b.id::text AND d.template_version=1
    FOR SHARE OF b;
    IF NOT FOUND THEN RETURN 'CONFLICT'; END IF;
    IF NOT active THEN RETURN 'CANCELLED'; END IF;
    UPDATE notification.deliveries SET segmented_push_dispatched_at=clock_timestamp()
    WHERE tenant_id=p_tenant AND id=p_delivery AND claim_token=p_claim AND status='SENDING'
        AND claim_until>clock_timestamp() AND segmented_push_dispatched_at IS NULL;
    IF FOUND THEN RETURN 'OK'; END IF;
    RETURN 'CONFLICT';
END
$$;
REVOKE ALL ON FUNCTION notification.mark_segmented_push_dispatch(uuid,uuid,uuid,uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION notification.mark_segmented_push_dispatch(uuid,uuid,uuid,uuid) TO planext4u_notification_runtime;

REVOKE ALL ON notification.segmented_push, notification.segmented_push_targets FROM PUBLIC;
GRANT SELECT ON notification.segmented_push, notification.segmented_push_targets TO planext4u_notification_runtime;
GRANT UPDATE (delivery_id,attempt_after,skipped) ON notification.segmented_push_targets TO planext4u_notification_runtime;
REVOKE ALL ON FUNCTION notification.apply_segmented_push(uuid,text,text,uuid,uuid) FROM PUBLIC;
REVOKE ALL ON FUNCTION notification.admin_segmented_push(uuid,text,uuid,integer) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION notification.apply_segmented_push(uuid,text,text,uuid,uuid) TO planext4u_admin_runtime;
GRANT EXECUTE ON FUNCTION notification.admin_segmented_push(uuid,text,uuid,integer) TO planext4u_admin_runtime;
RESET ROLE;
