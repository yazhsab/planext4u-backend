SET ROLE planext4u_admin_owner;

CREATE INDEX carrier_consignment_decision_events
    ON admin.operation_events(tenant_id,country,target_id,correlation_id,actor_id,created_at)
    WHERE action='ORDER.APPROVE_CARRIER_CONSIGNMENT' AND outcome='SUCCEEDED'
      AND reason IN ('PENDING_APPROVAL','FOUR_EYES_APPROVED');

-- Only a separate owner writer can consume a decision, and only while
-- the approved change and its audit event are in the same transaction.
CREATE FUNCTION admin.current_carrier_consignment_decision(
    p_tenant uuid,p_country text,p_order uuid,p_change text,p_requester uuid,p_approver uuid
) RETURNS jsonb LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    decision admin.changes%ROWTYPE;
    terms jsonb;
    xid_now xid;
    uuid_pattern constant text := '^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$';
    zero constant text := '00000000-0000-0000-0000-000000000000';
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
       OR (p_country IN ('IN','NG') AND p_change ~ '^change-[a-f0-9]{64}$' AND p_requester<>p_approver
           AND zero::uuid<>ALL(ARRAY[p_tenant,p_order,p_requester,p_approver])) IS NOT TRUE
    THEN RETURN NULL; END IF;
    xid_now:=pg_current_xact_id_if_assigned()::xid;
    IF xid_now IS NULL THEN RETURN NULL; END IF;
    SELECT c.* INTO decision FROM admin.changes c
        WHERE c.id=p_change AND c.tenant_id=p_tenant AND c.country=p_country::char(2)
          AND c.status='EXECUTED' AND c.risk='HIGH' AND c.revision=2 AND c.xmin=xid_now
          AND c.requested_by=p_requester AND c.approved_by=p_approver
          AND c.command->>'domain'='ORDER' AND c.command->>'action'='APPROVE_CARRIER_CONSIGNMENT'
          AND c.command->>'target_id'=p_order::text
          AND c.command->>'correlation_id' ~ '^[a-zA-Z0-9._:-]{1,128}$'
          AND c.created_at<=c.updated_at AND c.updated_at BETWEEN clock_timestamp()-interval '5 minutes' AND clock_timestamp()
        FOR SHARE NOWAIT;
    IF NOT FOUND THEN RETURN NULL; END IF;
    terms:=decision.command->'payload';
    IF jsonb_typeof(terms) IS DISTINCT FROM 'object' THEN RETURN NULL; END IF;
    IF (SELECT count(*) FROM jsonb_object_keys(terms))<>9 OR (
        terms->>'customer_id' ~ uuid_pattern AND terms->>'customer_id'<>zero
        AND terms->>'vendor_id' ~ uuid_pattern AND terms->>'vendor_id'<>zero
        AND p_requester::text<>ALL(ARRAY[terms->>'customer_id',terms->>'vendor_id'])
        AND p_approver::text<>ALL(ARRAY[terms->>'customer_id',terms->>'vendor_id'])
        AND (terms->>'shipment_id'='' OR (terms->>'shipment_id' ~ uuid_pattern AND terms->>'shipment_id'<>zero))
        AND jsonb_typeof(terms->'ordering_revision')='number'
        AND CASE WHEN terms->>'ordering_revision' ~ '^[1-9][0-9]{0,15}$'
            THEN (terms->>'ordering_revision')::numeric<=9007199254740991 ELSE false END
        AND terms->>'authority_id' ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'
        AND terms->>'generation_id' ~ uuid_pattern AND terms->>'generation_id'<>zero
        AND terms->>'consignment_reference' ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'
        AND terms->>'provider_record_sha256' ~ '^[a-f0-9]{64}$' AND terms->>'provider_record_sha256'<>repeat('0',64)
        AND terms->>'verification_key_sha256' ~ '^[a-f0-9]{64}$' AND terms->>'verification_key_sha256'<>repeat('0',64)
    ) IS NOT TRUE THEN RETURN NULL; END IF;
    IF NOT EXISTS (
        SELECT 1 FROM admin.operation_events e
        WHERE e.tenant_id=p_tenant AND e.country=p_country::char(2) AND e.target_id=p_order::text
          AND e.action='ORDER.APPROVE_CARRIER_CONSIGNMENT' AND e.outcome='SUCCEEDED' AND e.reason='PENDING_APPROVAL'
          AND e.correlation_id=decision.command->>'correlation_id' AND e.actor_id=p_requester AND e.xmin<>xid_now
          AND e.created_at BETWEEN decision.created_at AND decision.updated_at
    ) OR NOT EXISTS (
        SELECT 1 FROM admin.operation_events e
        WHERE e.tenant_id=p_tenant AND e.country=p_country::char(2) AND e.target_id=p_order::text
          AND e.action='ORDER.APPROVE_CARRIER_CONSIGNMENT' AND e.outcome='SUCCEEDED' AND e.reason='FOUR_EYES_APPROVED'
          AND e.correlation_id=decision.command->>'correlation_id' AND e.actor_id=p_approver AND e.xmin=xid_now
          AND e.created_at BETWEEN decision.updated_at AND clock_timestamp()
    ) THEN RETURN NULL; END IF;
    RETURN terms;
EXCEPTION WHEN lock_not_available THEN RETURN NULL;
END $$;
REVOKE ALL ON FUNCTION admin.current_carrier_consignment_decision(uuid,text,uuid,text,uuid,uuid) FROM PUBLIC;
GRANT USAGE ON SCHEMA admin TO planext4u_ordering_owner;
GRANT EXECUTE ON FUNCTION admin.current_carrier_consignment_decision(uuid,text,uuid,text,uuid,uuid) TO planext4u_ordering_owner;

RESET ROLE;
