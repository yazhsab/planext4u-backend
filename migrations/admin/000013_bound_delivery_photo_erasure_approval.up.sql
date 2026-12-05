SET ROLE planext4u_admin_owner;
CREATE FUNCTION admin.bound_delivery_photo_erasure_approved(
    p_tenant uuid,p_country text,p_rider uuid,p_change text,p_revision bigint,p_evidence uuid,
    p_namespace uuid,p_descriptor text,p_task uuid,p_order uuid,p_customer uuid,p_used uuid,p_asset uuid,p_reservation text
) RETURNS boolean LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE requester text; approver text;
BEGIN
    SELECT c.requested_by,c.approved_by INTO requester,approver FROM admin.changes c
    WHERE c.id=p_change AND c.tenant_id=p_tenant AND c.country=p_country AND c.country='IN'
        AND c.status='EXECUTED' AND c.risk='HIGH' AND c.approved_by<>c.requested_by
        AND c.command->>'domain'='POLICY' AND c.command->>'action'='ERASE_BOUND_DELIVERY_PHOTO_VERSIONS'
        AND c.command->>'target_id'=p_rider::text
        AND c.command->'payload'=jsonb_build_object('jurisdiction',p_country,'expected_revision',p_revision,'evidence_id',p_evidence,
            'namespace_id',p_namespace,'descriptor_sha256',p_descriptor,'task_id',p_task,'order_id',p_order,'customer_id',p_customer,
            'used_photo_id',p_used,'asset_id',p_asset,'expected_asset_revision',4,'reservation_change_id',p_reservation)
        AND EXISTS(SELECT 1 FROM admin.operation_events e WHERE e.tenant_id=c.tenant_id AND e.country=c.country AND e.actor_id=c.approved_by
            AND e.action='POLICY.ERASE_BOUND_DELIVERY_PHOTO_VERSIONS' AND e.target_id=p_rider::text AND e.outcome='SUCCEEDED'
            AND e.reason='FOUR_EYES_APPROVED' AND e.correlation_id=c.command->>'correlation_id' AND e.created_at>=c.updated_at)
    FOR SHARE OF c;
    IF NOT FOUND THEN RETURN false; END IF;
    RETURN configuration.bound_photo_erasure_admins_current(p_tenant,p_country,requester,approver);
END $$;
REVOKE ALL ON FUNCTION admin.bound_delivery_photo_erasure_approved(uuid,text,uuid,text,bigint,uuid,uuid,text,uuid,uuid,uuid,uuid,uuid,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION admin.bound_delivery_photo_erasure_approved(uuid,text,uuid,text,bigint,uuid,uuid,text,uuid,uuid,uuid,uuid,uuid,text) TO planext4u_media_owner;
RESET ROLE;
