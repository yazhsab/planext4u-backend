SET ROLE planext4u_bankverification_owner;
DO $guard$ BEGIN
 IF EXISTS(SELECT 1 FROM bankverification.sessions WHERE application_role='FRANCHISE') THEN
  RAISE EXCEPTION 'Franchise verification history prevents this downgrade';
 END IF;
END $guard$;
DROP VIEW bankverification.franchise_destinations;
ALTER TABLE bankverification.sessions
 DROP COLUMN destination_reference,
 DROP CONSTRAINT sessions_application_role_check,
 ADD CONSTRAINT sessions_application_role_check CHECK(application_role IN ('VENDOR','RIDER'));
RESET ROLE;
