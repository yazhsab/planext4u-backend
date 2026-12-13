SET ROLE planext4u_identity_owner;
GRANT USAGE ON SCHEMA identity TO planext4u_social_owner;
GRANT EXECUTE ON FUNCTION identity.privacy_export_session(text,char,text,text)
 TO planext4u_social_owner;
RESET ROLE;
