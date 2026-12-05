SET ROLE planext4u_configuration_owner;
DO $$ BEGIN
 IF EXISTS(SELECT 1 FROM configuration.organization_commands) THEN
  RAISE EXCEPTION 'organization records and audit history must be reconciled before schema rollback';
 END IF;
END $$;
DROP TABLE configuration.organization_history;
DROP TABLE configuration.reporting_memberships;
DROP TABLE configuration.reporting_nodes;
DROP TABLE configuration.geography_postal_codes;
DROP TABLE configuration.geography_nodes;
DROP TABLE configuration.organization_commands;
RESET ROLE;
