SET ROLE planext4u_admin_owner;

CREATE INDEX ready_identity_document_erasure_approval_events
    ON admin.operation_events (tenant_id, country, correlation_id, created_at)
    WHERE action='POLICY.ERASE_READY_IDENTITY_DOCUMENT_VERSIONS'
      AND outcome='SUCCEEDED' AND reason='FOUR_EYES_APPROVED';

-- READY originals require a separately authorized action. Pending-upload and
-- first-expired approval receipts cannot be reused to authorize this cohort.
CREATE FUNCTION admin.ready_identity_document_erasure_approved(
    p_tenant uuid, p_country text, p_subject text, p_change text,
    p_revision bigint, p_evidence uuid
) RETURNS boolean LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT EXISTS (
        SELECT 1 FROM admin.changes c
        WHERE c.id=p_change AND c.tenant_id=p_tenant AND c.country=p_country
          AND c.country IN ('IN','NG') AND c.status='EXECUTED' AND c.risk='HIGH'
          AND c.approved_by IS NOT NULL AND c.approved_by<>c.requested_by
          AND c.command->>'domain'='POLICY' AND c.command->>'action'='ERASE_READY_IDENTITY_DOCUMENT_VERSIONS'
          AND c.command->>'target_id'=p_subject
          AND c.command->'payload'=jsonb_build_object('jurisdiction',p_country,'expected_revision',p_revision,'evidence_id',p_evidence::text)
          AND EXISTS (SELECT 1 FROM admin.operation_events e
              WHERE e.tenant_id=c.tenant_id AND e.country=c.country AND e.actor_id=c.approved_by
                AND e.action='POLICY.ERASE_READY_IDENTITY_DOCUMENT_VERSIONS' AND e.target_id=p_subject
                AND e.outcome='SUCCEEDED' AND e.reason='FOUR_EYES_APPROVED'
                AND e.correlation_id=c.command->>'correlation_id' AND e.created_at>=c.updated_at)
    );
$$;
REVOKE ALL ON FUNCTION admin.ready_identity_document_erasure_approved(uuid,text,text,text,bigint,uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION admin.ready_identity_document_erasure_approved(uuid,text,text,text,bigint,uuid) TO planext4u_media_owner;
RESET ROLE;
