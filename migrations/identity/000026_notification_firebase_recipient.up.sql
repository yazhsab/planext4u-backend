SET ROLE planext4u_identity_owner;
-- Only the notification runtime can resolve a specific currently contactable
-- Firebase subject. Email addresses never enter the outbox or this database.
CREATE FUNCTION identity.notification_firebase_recipient(tenant text, region text, subject text)
RETURNS text LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE uid text;
BEGIN
 IF region IS DISTINCT FROM 'IN' OR NOT identity.notification_subject_is_contactable(tenant,region,subject)
 THEN RETURN NULL; END IF;
 SELECT i.provider_subject INTO uid FROM identity.identities i
  WHERE i.id=subject AND i.tenant_id=tenant AND i.provider='firebase';
 RETURN uid;
END $$;
REVOKE ALL ON FUNCTION identity.notification_firebase_recipient(text,text,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION identity.notification_firebase_recipient(text,text,text) TO planext4u_notification_runtime;
RESET ROLE;
