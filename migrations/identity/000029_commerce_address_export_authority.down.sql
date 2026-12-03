SET ROLE planext4u_identity_owner;
REVOKE EXECUTE ON FUNCTION identity.privacy_export_session(text,char,text,text)
 FROM planext4u_commerce_owner;
RESET ROLE;
