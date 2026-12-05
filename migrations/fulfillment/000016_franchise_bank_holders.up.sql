SET ROLE planext4u_fulfillment_owner;
CREATE VIEW fulfillment.franchise_bank_holders AS
 SELECT DISTINCT tenant_id,country,holder_id AS subject_id
 FROM fulfillment.franchise_licenses
 WHERE valid_from<=clock_timestamp() AND (valid_until IS NULL OR valid_until>clock_timestamp());
GRANT USAGE ON SCHEMA fulfillment TO planext4u_bankverification_runtime;
GRANT SELECT ON fulfillment.franchise_bank_holders TO planext4u_bankverification_runtime;
RESET ROLE;
