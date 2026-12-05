DO $$ BEGIN
    IF NOT EXISTS(SELECT FROM pg_roles WHERE rolname='planext4u_media_bound_photo_restore_recovery_runtime') THEN
        CREATE ROLE planext4u_media_bound_photo_restore_recovery_runtime NOLOGIN NOINHERIT NOSUPERUSER NOCREATEROLE NOCREATEDB NOREPLICATION NOBYPASSRLS;
    ELSIF EXISTS(SELECT FROM pg_roles WHERE rolname='planext4u_media_bound_photo_restore_recovery_runtime'
        AND (rolcanlogin OR rolinherit OR rolsuper OR rolcreaterole OR rolcreatedb OR rolreplication OR rolbypassrls)) THEN
        RAISE EXCEPTION 'invalid bound photo restore recovery role';
    END IF;
END $$;
