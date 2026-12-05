SET ROLE planext4u_bankverification_owner;
CREATE VIEW bankverification.settlement_destinations AS
 SELECT id,tenant_id,country,subject_id,application_role,reference,provider_id,expected_name,destination_reference,status,updated_at
 FROM bankverification.sessions WHERE application_role IN('VENDOR','RIDER') AND status='VERIFIED' AND destination_reference<>'';
GRANT USAGE ON SCHEMA bankverification TO planext4u_fulfillment_runtime,planext4u_admin_runtime;
GRANT SELECT ON bankverification.settlement_destinations TO planext4u_fulfillment_runtime,planext4u_admin_runtime;
RESET ROLE;
