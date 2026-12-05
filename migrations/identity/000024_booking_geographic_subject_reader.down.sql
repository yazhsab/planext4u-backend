SET ROLE planext4u_identity_owner;
REVOKE SELECT ON identity.geographic_subject_authority, identity.classified_business_authority FROM planext4u_booking_runtime;
REVOKE EXECUTE ON FUNCTION identity.classified_subject_is_active(text,text,text) FROM planext4u_booking_runtime;
RESET ROLE;
