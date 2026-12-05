SET ROLE planext4u_admin_owner;

CREATE INDEX vendor_bank_replacement_approval_events
    ON admin.operation_events (tenant_id,country,correlation_id,created_at)
    WHERE action='POLICY.REPLACE_VENDOR_BANK_DESTINATION'
      AND outcome='SUCCEEDED' AND reason='FOUR_EYES_APPROVED';

CREATE FUNCTION admin.scoped_vendor_bank_replacement_approved(
    p_tenant uuid, p_country text, p_vendor uuid, p_change text,
    p_requester uuid, p_approver uuid, p_revision bigint, p_proposal uuid
) RETURNS boolean LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT p_country='IN' AND p_revision>0 AND p_requester<>p_approver
        AND p_requester<>p_vendor AND p_approver<>p_vendor AND EXISTS (
        SELECT 1 FROM admin.changes c
        WHERE c.id=p_change AND c.tenant_id=p_tenant AND c.country=p_country
          AND c.status='EXECUTED' AND c.risk='HIGH'
          AND c.requested_by=p_requester AND c.approved_by=p_approver
          AND c.command->>'domain'='POLICY'
          AND c.command->>'action'='REPLACE_VENDOR_BANK_DESTINATION'
          AND c.command->>'target_id'=p_vendor::text
          AND c.command->'payload'=jsonb_build_object(
              'expected_application_revision',p_revision,'proposal_id',p_proposal::text)
          AND EXISTS (SELECT 1 FROM admin.operation_events e
              WHERE e.tenant_id=c.tenant_id AND e.country=c.country AND e.actor_id=p_approver
                AND e.action='POLICY.REPLACE_VENDOR_BANK_DESTINATION' AND e.target_id=p_vendor::text
                AND e.outcome='SUCCEEDED' AND e.reason='FOUR_EYES_APPROVED'
                AND e.correlation_id=c.command->>'correlation_id' AND e.created_at>=c.updated_at)
    );
$$;
REVOKE ALL ON FUNCTION admin.scoped_vendor_bank_replacement_approved(uuid,text,uuid,text,uuid,uuid,bigint,uuid) FROM PUBLIC;
GRANT USAGE ON SCHEMA admin TO planext4u_supply_owner;
GRANT EXECUTE ON FUNCTION admin.scoped_vendor_bank_replacement_approved(uuid,text,uuid,text,uuid,uuid,bigint,uuid) TO planext4u_supply_owner;
RESET ROLE;
