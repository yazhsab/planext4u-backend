SET ROLE planext4u_admin_owner;

CREATE INDEX scoped_account_erasure_approval_events
    ON admin.operation_events (tenant_id, country, correlation_id, created_at)
    WHERE action IN ('POLICY.ERASE_SAVED_ADDRESSES', 'POLICY.ERASE_PRIVATE_MEDIA_VERSIONS')
      AND outcome='SUCCEEDED' AND reason='FOUR_EYES_APPROVED';

CREATE FUNCTION admin.scoped_account_erasure_approved(
    p_tenant uuid, p_country text, p_subject text, p_change text,
    p_revision bigint, p_evidence uuid, p_action text
) RETURNS boolean LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT p_action IN ('ERASE_SAVED_ADDRESSES','ERASE_PRIVATE_MEDIA_VERSIONS') AND EXISTS (
        SELECT 1 FROM admin.changes c
        WHERE c.id=p_change AND c.tenant_id=p_tenant AND c.country=p_country
          AND c.country IN ('IN','NG') AND c.status='EXECUTED' AND c.risk='HIGH'
          AND c.approved_by IS NOT NULL AND c.approved_by<>c.requested_by
          AND c.command->>'domain'='POLICY' AND c.command->>'action'=p_action
          AND c.command->>'target_id'=p_subject
          AND c.command->'payload'=jsonb_build_object('jurisdiction',p_country,'expected_revision',p_revision,'evidence_id',p_evidence::text)
          AND EXISTS (SELECT 1 FROM admin.operation_events e
              WHERE e.tenant_id=c.tenant_id AND e.country=c.country AND e.actor_id=c.approved_by
                AND e.action IN ('POLICY.ERASE_SAVED_ADDRESSES', 'POLICY.ERASE_PRIVATE_MEDIA_VERSIONS')
                AND e.action='POLICY.'||p_action AND e.target_id=p_subject
                AND e.outcome='SUCCEEDED' AND e.reason='FOUR_EYES_APPROVED'
                AND e.correlation_id=c.command->>'correlation_id' AND e.created_at>=c.updated_at)
    );
$$;
REVOKE ALL ON FUNCTION admin.scoped_account_erasure_approved(uuid,text,text,text,bigint,uuid,text) FROM PUBLIC;
GRANT USAGE ON SCHEMA admin TO planext4u_commerce_owner, planext4u_media_owner;
GRANT EXECUTE ON FUNCTION admin.scoped_account_erasure_approved(uuid,text,text,text,bigint,uuid,text) TO planext4u_commerce_owner, planext4u_media_owner;
RESET ROLE;
