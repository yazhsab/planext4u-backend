BEGIN;
SET ROLE planext4u_admin_owner;
CREATE FUNCTION admin.rider_decline_reasons_governed(t uuid,c char(2)) RETURNS boolean
LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,admin AS $$
 SELECT EXISTS(SELECT 1 FROM admin.master_data m
  WHERE m.tenant_id=t AND m.country=c AND m.kind='REASON'
    AND m.code IN ('TOO_FAR','VEHICLE_OR_CAPACITY','ENDING_DUTY','SAFETY_CONCERN','OTHER'))
$$;
REVOKE ALL ON FUNCTION admin.rider_decline_reasons_governed(uuid,char) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION admin.rider_decline_reasons_governed(uuid,char) TO planext4u_configuration_runtime;
RESET ROLE;
COMMIT;
