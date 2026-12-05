SET ROLE planext4u_identity_owner;
GRANT SELECT ON identity.geographic_subject_authority, identity.classified_business_authority TO planext4u_catalog_runtime;
GRANT EXECUTE ON FUNCTION identity.classified_subject_is_active(text,text,text),
 identity.participant_is_operational(text,text,text) TO planext4u_catalog_runtime;
RESET ROLE;
