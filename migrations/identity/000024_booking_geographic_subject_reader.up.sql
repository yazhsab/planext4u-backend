SET ROLE planext4u_identity_owner;
GRANT SELECT ON identity.geographic_subject_authority, identity.classified_business_authority TO planext4u_booking_runtime;
GRANT EXECUTE ON FUNCTION identity.classified_subject_is_active(text,text,text) TO planext4u_booking_runtime;
RESET ROLE;
