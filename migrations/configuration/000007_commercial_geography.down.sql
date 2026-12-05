SET ROLE planext4u_configuration_owner;
DO $$ BEGIN IF EXISTS(SELECT 1 FROM configuration.commercial_geo_commands) THEN
 RAISE EXCEPTION 'commercial geography audit receipts require archival before rollback'; END IF; END $$;
DROP TABLE configuration.commercial_geo_history,configuration.delivery_geographic_locations,
 configuration.vendor_geographic_reach,configuration.commercial_geo_commands;
RESET ROLE;
