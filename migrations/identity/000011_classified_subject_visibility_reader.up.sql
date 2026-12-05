SET ROLE planext4u_identity_owner;
GRANT USAGE ON SCHEMA identity TO planext4u_local_verticals_runtime;
GRANT SELECT ON identity.geographic_subject_authority TO planext4u_local_verticals_runtime;
GRANT EXECUTE ON FUNCTION identity.participant_is_operational(text,text,text) TO planext4u_local_verticals_runtime;
RESET ROLE;
