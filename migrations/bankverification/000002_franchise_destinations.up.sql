SET ROLE planext4u_bankverification_owner;
ALTER TABLE bankverification.sessions
 DROP CONSTRAINT sessions_application_role_check,
 ADD CONSTRAINT sessions_application_role_check CHECK(application_role IN ('VENDOR','RIDER','FRANCHISE')),
 ADD COLUMN destination_reference text NOT NULL DEFAULT '';
CREATE VIEW bankverification.franchise_destinations AS
 SELECT id,tenant_id,country,subject_id,reference,provider_id,expected_name,destination_reference,status,updated_at
 FROM bankverification.sessions
 WHERE application_role='FRANCHISE' AND status='VERIFIED' AND destination_reference<>'';
GRANT USAGE ON SCHEMA bankverification TO planext4u_admin_runtime;
GRANT SELECT ON bankverification.franchise_destinations TO planext4u_admin_runtime;
COMMENT ON COLUMN bankverification.sessions.destination_reference IS 'Opaque authenticated provider beneficiary token. Never account numbers or credentials; never returned by public bank endpoints.';
RESET ROLE;
