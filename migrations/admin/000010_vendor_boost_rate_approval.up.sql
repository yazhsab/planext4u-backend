SET ROLE planext4u_admin_owner;

CREATE INDEX vendor_boost_rate_approval_events
    ON admin.operation_events (tenant_id,country,target_id,correlation_id,created_at)
    WHERE action='CAMPAIGN.PUBLISH_VENDOR_BOOST_RATE'
      AND outcome='SUCCEEDED' AND reason='FOUR_EYES_APPROVED';

CREATE FUNCTION admin.approved_vendor_boost_rate(
    p_tenant uuid,p_country text,p_rate uuid,p_change text,p_requester uuid,p_approver uuid
) RETURNS jsonb LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT c.command->'payload' FROM admin.changes c
    WHERE c.id=p_change AND c.tenant_id=p_tenant AND c.country=p_country
      AND c.status='EXECUTED' AND c.risk='HIGH' AND c.revision=2
      AND c.requested_by=p_requester AND c.approved_by=p_approver AND p_requester<>p_approver
      AND c.command->>'domain'='CAMPAIGN' AND c.command->>'action'='PUBLISH_VENDOR_BOOST_RATE'
      AND c.command->>'target_id'=p_rate::text
      AND EXISTS (SELECT 1 FROM admin.operation_events e
          WHERE e.tenant_id=c.tenant_id AND e.country=c.country AND e.actor_id=p_approver
            AND e.action='CAMPAIGN.PUBLISH_VENDOR_BOOST_RATE' AND e.target_id=p_rate::text
            AND e.outcome='SUCCEEDED' AND e.reason='FOUR_EYES_APPROVED'
            AND e.correlation_id=c.command->>'correlation_id' AND e.created_at>=c.updated_at);
$$;
REVOKE ALL ON FUNCTION admin.approved_vendor_boost_rate(uuid,text,uuid,text,uuid,uuid) FROM PUBLIC;
GRANT USAGE ON SCHEMA admin TO planext4u_supply_owner;
GRANT EXECUTE ON FUNCTION admin.approved_vendor_boost_rate(uuid,text,uuid,text,uuid,uuid) TO planext4u_supply_owner;

RESET ROLE;
