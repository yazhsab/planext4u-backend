SET ROLE planext4u_supply_owner;

CREATE FUNCTION supply.lock_approved_carrier_vendor(p_tenant uuid,p_country text,p_vendor uuid)
RETURNS boolean LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' OR (
        p_country IN ('IN','NG') AND '00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[p_tenant,p_vendor])
    ) IS NOT TRUE THEN RETURN false; END IF;
    -- Use the same order as prospective participant admission and hold both
    -- scope locks until the carrier approval transaction commits.
    IF NOT pg_try_advisory_xact_lock_shared(hashtextextended('organization:'||p_tenant::text,0)) THEN RETURN false; END IF;
    IF NOT pg_try_advisory_xact_lock_shared(hashtextextended('commercialgeo:'||p_tenant::text,0)) THEN RETURN false; END IF;
    PERFORM 1 FROM supply.vendor_applications a
        WHERE (a.tenant_id,a.country,a.vendor_identity_id)=(p_tenant,p_country::char(2),p_vendor)
          AND a.status='APPROVED' AND a.verified FOR SHARE NOWAIT;
    IF NOT FOUND THEN RETURN false; END IF;
    RETURN identity.carrier_vendor_activity_allowed(p_tenant,p_country,p_vendor);
EXCEPTION WHEN lock_not_available THEN RETURN false;
END $$;
REVOKE ALL ON FUNCTION supply.lock_approved_carrier_vendor(uuid,text,uuid) FROM PUBLIC;
GRANT USAGE ON SCHEMA supply TO planext4u_ordering_owner;
GRANT EXECUTE ON FUNCTION supply.lock_approved_carrier_vendor(uuid,text,uuid) TO planext4u_ordering_owner;

RESET ROLE;
