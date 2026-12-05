DO $$ DECLARE callback_role oid;
BEGIN
    SELECT oid INTO callback_role FROM pg_roles WHERE rolname='planext4u_carrier_callback_runtime';
    IF callback_role IS NULL THEN
        CREATE ROLE planext4u_carrier_callback_runtime
            NOLOGIN NOINHERIT NOSUPERUSER NOCREATEROLE NOCREATEDB NOREPLICATION NOBYPASSRLS;
    ELSIF EXISTS (SELECT FROM pg_roles WHERE oid=callback_role
        AND (rolcanlogin OR rolinherit OR rolsuper OR rolcreaterole OR rolcreatedb OR rolreplication OR rolbypassrls))
        OR EXISTS (SELECT FROM pg_auth_members WHERE callback_role IN (roleid,member,grantor)) THEN
        RAISE EXCEPTION 'invalid isolated carrier callback role';
    END IF;
END $$;
