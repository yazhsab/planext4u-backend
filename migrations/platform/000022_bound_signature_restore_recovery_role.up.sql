DO $$ DECLARE worker oid;
BEGIN
    SELECT oid INTO worker FROM pg_roles WHERE rolname='planext4u_media_bound_restore_recovery_runtime';
    IF worker IS NULL THEN
        CREATE ROLE planext4u_media_bound_restore_recovery_runtime
            NOLOGIN NOINHERIT NOSUPERUSER NOCREATEROLE NOCREATEDB NOREPLICATION NOBYPASSRLS;
    ELSIF EXISTS (SELECT FROM pg_roles WHERE oid=worker
        AND (rolcanlogin OR rolinherit OR rolsuper OR rolcreaterole OR rolcreatedb OR rolreplication OR rolbypassrls))
        OR EXISTS (SELECT FROM pg_auth_members WHERE worker IN (roleid,member,grantor)) THEN
        RAISE EXCEPTION 'invalid bound signature restore recovery role';
    END IF;
END $$;
