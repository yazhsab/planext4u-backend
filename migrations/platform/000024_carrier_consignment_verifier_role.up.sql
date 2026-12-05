DO $$ DECLARE verifier oid;
BEGIN
    SELECT oid INTO verifier FROM pg_roles WHERE rolname='planext4u_carrier_consignment_verifier_runtime';
    IF verifier IS NULL THEN
        CREATE ROLE planext4u_carrier_consignment_verifier_runtime
            NOLOGIN NOINHERIT NOSUPERUSER NOCREATEROLE NOCREATEDB NOREPLICATION NOBYPASSRLS;
    ELSIF EXISTS (SELECT FROM pg_roles WHERE oid=verifier
        AND (rolcanlogin OR rolinherit OR rolsuper OR rolcreaterole OR rolcreatedb OR rolreplication OR rolbypassrls))
        OR EXISTS (SELECT FROM pg_auth_members WHERE verifier IN (roleid,member,grantor)) THEN
        RAISE EXCEPTION 'invalid isolated carrier consignment verifier role';
    END IF;
END $$;
