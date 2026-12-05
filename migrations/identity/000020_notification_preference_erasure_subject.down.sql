SET ROLE planext4u_identity_owner;
DROP FUNCTION identity.notification_preference_erasure_subject_effective(uuid,text);
REVOKE USAGE ON SCHEMA identity FROM planext4u_notification_owner;
RESET ROLE;
