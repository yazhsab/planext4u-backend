SET ROLE planext4u_identity_owner;
DROP FUNCTION identity.scoped_account_erasure_subject_effective(uuid,text);
DROP INDEX identity.account_export_unretired_for_erasure;
RESET ROLE;
