BEGIN;
SET ROLE planext4u_admin_owner;
CREATE FUNCTION admin.lock_rider_decline_reason(t uuid,c char(2),r text) RETURNS boolean
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog,admin AS $$
DECLARE governed boolean; allowed boolean;
BEGIN
 IF r NOT IN ('TOO_FAR','VEHICLE_OR_CAPACITY','ENDING_DUTY','SAFETY_CONCERN','OTHER') THEN RETURN false; END IF;
 -- The admin writer takes this same country lock before inserting or changing
 -- a master. The first governed entry and an in-flight decline cannot cross.
 PERFORM pg_advisory_xact_lock(hashtextextended(t::text||':'||trim(c::text)||':masters',0));
 SELECT EXISTS(SELECT 1 FROM admin.master_data m WHERE m.tenant_id=t AND m.country=c
   AND m.kind='REASON' AND m.code IN ('TOO_FAR','VEHICLE_OR_CAPACITY','ENDING_DUTY','SAFETY_CONCERN','OTHER')) INTO governed;
 IF NOT governed THEN RETURN true; END IF;
 SELECT m.active INTO allowed FROM admin.master_data m WHERE m.tenant_id=t AND m.country=c
   AND m.kind='REASON' AND m.code=r FOR SHARE;
 RETURN COALESCE(allowed,false);
END $$;
REVOKE ALL ON FUNCTION admin.lock_rider_decline_reason(uuid,char,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION admin.lock_rider_decline_reason(uuid,char,text) TO planext4u_fulfillment_runtime;
RESET ROLE;
COMMIT;
