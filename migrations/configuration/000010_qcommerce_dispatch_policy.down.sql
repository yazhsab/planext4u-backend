SET ROLE planext4u_configuration_owner;
DO $$ BEGIN IF EXISTS(SELECT 1 FROM configuration.qcommerce_dispatch_policy_commands) THEN RAISE EXCEPTION 'governed dispatch tariff history requires archival before rollback';END IF;END $$;
DROP TABLE configuration.qcommerce_dispatch_policy_versions,configuration.qcommerce_dispatch_policies,configuration.qcommerce_dispatch_policy_commands;
RESET ROLE;
