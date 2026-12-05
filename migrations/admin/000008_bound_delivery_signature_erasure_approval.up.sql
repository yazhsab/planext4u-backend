SET ROLE planext4u_admin_owner;

CREATE INDEX bound_delivery_signature_erasure_approval_events
    ON admin.operation_events (tenant_id, country, correlation_id, created_at)
    WHERE action='POLICY.ERASE_BOUND_DELIVERY_SIGNATURE_VERSIONS'
      AND outcome='SUCCEEDED' AND reason='FOUR_EYES_APPROVED';

CREATE FUNCTION admin.bound_delivery_signature_erasure_approved(
    p_tenant uuid, p_country text, p_subject text, p_change text,
    p_revision bigint, p_evidence uuid, p_namespace uuid, p_descriptor_sha256 text
) RETURNS boolean LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT p_revision IS NOT NULL AND p_revision>0
      AND p_evidence IS NOT NULL AND p_evidence<>'00000000-0000-0000-0000-000000000000'::uuid
      AND p_namespace IS NOT NULL AND p_namespace<>'00000000-0000-0000-0000-000000000000'::uuid
      AND p_descriptor_sha256 IS NOT NULL AND p_descriptor_sha256 ~ '^[0-9a-f]{64}$'
      AND p_subject IS NOT NULL AND p_subject<>'00000000-0000-0000-0000-000000000000'
      AND p_subject ~ '^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$'
      AND EXISTS (
        SELECT 1 FROM admin.changes c
        WHERE c.id=p_change AND c.tenant_id=p_tenant AND c.country=p_country
          AND c.country IN ('IN','NG') AND c.status='EXECUTED' AND c.risk='HIGH'
          AND c.approved_by IS NOT NULL AND c.approved_by<>c.requested_by
          AND c.command->>'domain'='POLICY' AND c.command->>'action'='ERASE_BOUND_DELIVERY_SIGNATURE_VERSIONS'
          AND c.command->>'target_id'=p_subject
          AND c.command->'payload'=jsonb_build_object('jurisdiction',p_country,'expected_revision',p_revision,
              'evidence_id',p_evidence::text,'namespace_id',p_namespace::text,'descriptor_sha256',p_descriptor_sha256)
          AND EXISTS (SELECT 1 FROM admin.operation_events e
              WHERE e.tenant_id=c.tenant_id AND e.country=c.country AND e.actor_id=c.approved_by
                AND e.action='POLICY.ERASE_BOUND_DELIVERY_SIGNATURE_VERSIONS' AND e.target_id=p_subject
                AND e.outcome='SUCCEEDED' AND e.reason='FOUR_EYES_APPROVED'
                AND e.correlation_id=c.command->>'correlation_id' AND e.created_at>=c.updated_at)
      );
$$;
REVOKE ALL ON FUNCTION admin.bound_delivery_signature_erasure_approved(uuid,text,text,text,bigint,uuid,uuid,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION admin.bound_delivery_signature_erasure_approved(uuid,text,text,text,bigint,uuid,uuid,text) TO planext4u_media_owner;
RESET ROLE;
