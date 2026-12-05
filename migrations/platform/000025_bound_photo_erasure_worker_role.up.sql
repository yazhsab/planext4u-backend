DO $$ BEGIN
    IF NOT EXISTS(SELECT FROM pg_roles WHERE rolname='planext4u_media_bound_photo_erasure_runtime') THEN
        CREATE ROLE planext4u_media_bound_photo_erasure_runtime NOLOGIN NOINHERIT NOSUPERUSER NOCREATEROLE NOCREATEDB NOREPLICATION NOBYPASSRLS;
    ELSIF EXISTS(SELECT FROM pg_roles WHERE rolname='planext4u_media_bound_photo_erasure_runtime'
        AND (rolcanlogin OR rolinherit OR rolsuper OR rolcreaterole OR rolcreatedb OR rolreplication OR rolbypassrls)) THEN
        RAISE EXCEPTION 'invalid bound photo erasure role';
    END IF;
END $$;
