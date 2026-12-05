SET ROLE planext4u_admin_owner;

CREATE INDEX bound_photo_restore_recovery_approval_events
    ON admin.operation_events(tenant_id,country,correlation_id,created_at)
    WHERE action='POLICY.RECOVER_BOUND_DELIVERY_PHOTO_VERSIONS'
      AND outcome='SUCCEEDED' AND reason='FOUR_EYES_APPROVED';

CREATE FUNCTION admin.bound_delivery_photo_restore_recovery_approved(
    p_tenant uuid,p_country text,p_rider uuid,p_change text,p_revision bigint,p_evidence uuid,
    p_namespace uuid,p_descriptor text,p_restore_id uuid,p_generation bigint,p_checkpoint text,p_inventory text,
    p_asset uuid,p_anchor text,p_prior_pending text,p_incident_started_at timestamptz
) RETURNS boolean LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE requester text; approver text;
BEGIN
    IF (p_country='IN' AND p_revision>0 AND p_generation>0
        AND '00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[p_tenant,p_rider,p_evidence,p_namespace,p_restore_id,p_asset])
        AND p_change ~ '^change-[0-9a-f]{64}$' AND isfinite(p_incident_started_at) AND p_incident_started_at<=clock_timestamp()
        AND p_descriptor ~ '^[0-9a-f]{64}$' AND p_checkpoint ~ '^[0-9a-f]{64}$' AND p_inventory ~ '^[0-9a-f]{64}$'
        AND p_anchor ~ '^[0-9a-f]{64}$' AND p_prior_pending ~ '^[0-9a-f]{64}$'
        AND repeat('0',64)<>ALL(ARRAY[p_descriptor,p_checkpoint,p_inventory,p_anchor,p_prior_pending])) IS NOT TRUE THEN RETURN false; END IF;
    SELECT c.requested_by,c.approved_by INTO requester,approver FROM admin.changes c
    WHERE c.id=p_change AND c.tenant_id=p_tenant AND c.country=p_country AND c.country='IN'
        AND c.status='EXECUTED' AND c.risk='HIGH' AND c.approved_by IS NOT NULL AND c.approved_by<>c.requested_by
        AND c.created_at>=p_incident_started_at AND c.updated_at>=c.created_at AND c.updated_at<=clock_timestamp()
        AND c.command->>'domain'='POLICY' AND c.command->>'action'='RECOVER_BOUND_DELIVERY_PHOTO_VERSIONS'
        AND c.command->>'target_id'=p_rider::text
        AND c.command->'payload'=jsonb_build_object('jurisdiction',p_country,'expected_revision',p_revision,'evidence_id',p_evidence::text,
            'namespace_id',p_namespace::text,'descriptor_sha256',p_descriptor,'restore_id',p_restore_id::text,
            'source_generation',p_generation,'source_checkpoint_sha256',p_checkpoint,'source_inventory_sha256',p_inventory,
            'asset_id',p_asset::text,'anchor_sha256',p_anchor,'prior_pending_sha256',p_prior_pending)
        AND EXISTS(SELECT 1 FROM admin.operation_events e WHERE e.tenant_id=c.tenant_id AND e.country=c.country AND e.actor_id=c.approved_by
            AND e.action='POLICY.RECOVER_BOUND_DELIVERY_PHOTO_VERSIONS' AND e.target_id=p_rider::text
            AND e.outcome='SUCCEEDED' AND e.reason='FOUR_EYES_APPROVED' AND e.correlation_id=c.command->>'correlation_id'
            AND e.created_at>=c.updated_at AND e.created_at<=clock_timestamp())
    FOR SHARE OF c;
    IF NOT FOUND THEN RETURN false; END IF;
    RETURN configuration.bound_photo_erasure_admins_current(p_tenant,p_country,requester,approver);
END $$;
REVOKE ALL ON FUNCTION admin.bound_delivery_photo_restore_recovery_approved(
    uuid,text,uuid,text,bigint,uuid,uuid,text,uuid,bigint,text,text,uuid,text,text,timestamptz) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION admin.bound_delivery_photo_restore_recovery_approved(
    uuid,text,uuid,text,bigint,uuid,uuid,text,uuid,bigint,text,text,uuid,text,text,timestamptz) TO planext4u_media_owner;

RESET ROLE;
