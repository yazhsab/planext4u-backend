SET ROLE planext4u_configuration_owner;

-- Narrow dispatch-time authority, matching the managed PROGRAM_SETUP:PUBLISH
-- role composition. No session's historical role list can supply authority.
CREATE FUNCTION configuration.bound_photo_erasure_admins_current(p_tenant uuid,p_country text,p_requester text,p_approver text)
RETURNS boolean LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE actor text; assigned text[]; selected_role text; canonical_role text; allowed boolean; override boolean;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' OR
        (p_country='IN' AND p_tenant<>'00000000-0000-0000-0000-000000000000'::uuid AND p_requester<>p_approver
            AND p_requester ~ '^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$' AND p_approver ~ '^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$') IS NOT TRUE THEN RETURN false; END IF;
    PERFORM pg_advisory_xact_lock_shared(hashtextextended('admin-policy:GLOBAL:*',0));
    PERFORM pg_advisory_xact_lock_shared(hashtextextended('admin-policy:'||p_tenant::text||':'||p_country,0));
    PERFORM 1 FROM configuration.admin_policy_revisions
        WHERE (tenant_id='GLOBAL' AND country='*') OR (tenant_id=p_tenant::text AND country=p_country) ORDER BY tenant_id,country FOR SHARE;
    FOREACH actor IN ARRAY ARRAY[p_requester,p_approver] LOOP
        SELECT roles INTO assigned FROM configuration.admin_role_bindings
            WHERE tenant_id=p_tenant::text AND country=p_country AND subject_id=actor FOR SHARE;
        IF NOT FOUND OR cardinality(assigned) NOT BETWEEN 1 AND 8
            OR cardinality(assigned)<>(SELECT count(DISTINCT r) FROM unnest(assigned) r)
            OR EXISTS(SELECT 1 FROM unnest(assigned) r WHERE r IS NULL OR r NOT IN('SUPER_ADMIN','PLATFORM_ADMIN','TENANT_ADMIN','PROGRAM_ADMIN','CONTENT_ADMIN','PROMOTION_MANAGER','PARTICIPANT_ADMIN','VIEWER','COUNTRY_ADMIN','SUPPORT_ADMIN','AUDITOR')) THEN RETURN false; END IF;
        allowed:=false;
        FOREACH selected_role IN ARRAY assigned LOOP
            IF selected_role='SUPER_ADMIN' THEN allowed:=true; EXIT; END IF;
            IF selected_role IN('VIEWER','AUDITOR','SUPPORT_ADMIN') THEN CONTINUE; END IF;
            canonical_role:=CASE selected_role WHEN 'COUNTRY_ADMIN' THEN 'TENANT_ADMIN' ELSE selected_role END;
            SELECT c.allowed INTO override FROM configuration.admin_permission_cells c WHERE c.tenant_id=p_tenant::text AND c.country=p_country
                AND c.role=canonical_role AND c.section='PROGRAM_SETUP' AND c.action='PUBLISH' FOR SHARE;
            IF NOT FOUND THEN
                SELECT c.allowed INTO override FROM configuration.admin_permission_cells c WHERE c.tenant_id='GLOBAL' AND c.country='*'
                    AND c.role=canonical_role AND c.section='PROGRAM_SETUP' AND c.action='PUBLISH' FOR SHARE;
                IF NOT FOUND THEN override:=selected_role IN('PLATFORM_ADMIN','TENANT_ADMIN','PROGRAM_ADMIN','COUNTRY_ADMIN'); END IF;
            END IF;
            allowed:=allowed OR override;
        END LOOP;
        IF allowed IS NOT TRUE THEN RETURN false; END IF;
    END LOOP;
    RETURN true;
END $$;
REVOKE ALL ON FUNCTION configuration.bound_photo_erasure_admins_current(uuid,text,text,text) FROM PUBLIC;
GRANT USAGE ON SCHEMA configuration TO planext4u_admin_owner;
GRANT EXECUTE ON FUNCTION configuration.bound_photo_erasure_admins_current(uuid,text,text,text) TO planext4u_admin_owner;
RESET ROLE;
