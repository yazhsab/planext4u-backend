SET ROLE planext4u_identity_owner;
DROP TRIGGER geographic_role_mutation ON identity.identity_roles;
DROP FUNCTION identity.lock_geographic_role_mutation();
DROP TRIGGER geographic_subject_mutation ON identity.identities;
DROP FUNCTION identity.lock_geographic_subject_mutation();
DROP VIEW identity.geographic_subject_authority;
RESET ROLE;
