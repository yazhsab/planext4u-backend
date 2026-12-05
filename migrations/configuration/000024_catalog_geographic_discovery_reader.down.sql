SET ROLE planext4u_configuration_owner;
REVOKE SELECT ON configuration.geography_nodes, configuration.geography_postal_codes,
 configuration.vendor_geographic_reach, configuration.delivery_geographic_locations,
 configuration.classified_city_geography FROM planext4u_catalog_runtime;
REVOKE USAGE ON SCHEMA configuration FROM planext4u_catalog_runtime;
RESET ROLE;
