SET ROLE planext4u_identity_owner;
REVOKE SELECT ON identity.geographic_subject_authority FROM planext4u_local_verticals_runtime;
REVOKE EXECUTE ON FUNCTION identity.participant_is_operational(text,text,text) FROM planext4u_local_verticals_runtime;
REVOKE USAGE ON SCHEMA identity FROM planext4u_local_verticals_runtime;
RESET ROLE;
