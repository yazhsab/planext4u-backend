SET ROLE planext4u_identity_owner;
DROP VIEW identity.classified_business_authority;
DROP FUNCTION identity.classified_subject_is_active(text,text,text);
RESET ROLE;
