SET ROLE planext4u_admin_owner;

CREATE INDEX order_email_template_approval_events
    ON admin.operation_events (tenant_id,country,correlation_id,created_at)
    WHERE action='SUPPORT.PUBLISH_ORDER_EMAIL_TEMPLATE'
      AND outcome='SUCCEEDED' AND reason='FOUR_EYES_APPROVED';

CREATE FUNCTION admin.approved_order_email_template(
    p_tenant uuid,p_country text,p_change text,p_requester uuid,p_approver uuid
) RETURNS jsonb LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path=pg_catalog,pg_temp AS $$
    SELECT c.command->'payload' FROM admin.changes c
    WHERE c.id=p_change AND c.tenant_id=p_tenant AND c.country=p_country AND p_country='IN'
      AND c.status='EXECUTED' AND c.risk='HIGH' AND c.revision=2
      AND c.requested_by=p_requester AND c.approved_by=p_approver AND p_requester<>p_approver
      AND c.command->>'domain'='SUPPORT' AND c.command->>'action'='PUBLISH_ORDER_EMAIL_TEMPLATE'
      AND c.command->>'target_id'='order-confirmation'
      AND EXISTS (SELECT 1 FROM admin.operation_events e
          WHERE e.tenant_id=c.tenant_id AND e.country=c.country AND e.actor_id=p_approver
            AND e.action='SUPPORT.PUBLISH_ORDER_EMAIL_TEMPLATE' AND e.target_id='order-confirmation'
            AND e.outcome='SUCCEEDED' AND e.reason='FOUR_EYES_APPROVED'
            AND e.correlation_id=c.command->>'correlation_id' AND e.created_at>=c.updated_at);
$$;
REVOKE ALL ON FUNCTION admin.approved_order_email_template(uuid,text,text,uuid,uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION admin.approved_order_email_template(uuid,text,text,uuid,uuid) TO planext4u_notification_owner;

RESET ROLE;
