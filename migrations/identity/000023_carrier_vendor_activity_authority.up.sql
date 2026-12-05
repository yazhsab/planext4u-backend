SET ROLE planext4u_identity_owner;

CREATE FUNCTION identity.carrier_vendor_activity_allowed(p_tenant uuid,p_country text,p_vendor uuid)
RETURNS boolean LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' OR (
        p_country IN ('IN','NG') AND '00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[p_tenant,p_vendor])
    ) IS NOT TRUE THEN RETURN false; END IF;
    PERFORM 1 FROM identity.identity_roles r WHERE r.identity_id=p_vendor::text AND r.role='VENDOR' FOR SHARE NOWAIT;
    RETURN FOUND AND identity.participant_can_start_activity(p_tenant::text,p_country,p_vendor::text);
EXCEPTION WHEN lock_not_available THEN RETURN false;
END $$;
REVOKE ALL ON FUNCTION identity.carrier_vendor_activity_allowed(uuid,text,uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION identity.carrier_vendor_activity_allowed(uuid,text,uuid) TO planext4u_supply_owner;

RESET ROLE;
