SET ROLE planext4u_configuration_owner;
GRANT USAGE ON SCHEMA configuration TO planext4u_catalog_runtime;
GRANT SELECT ON configuration.geography_nodes, configuration.geography_postal_codes,
 configuration.vendor_geographic_reach, configuration.delivery_geographic_locations,
 configuration.classified_city_geography TO planext4u_catalog_runtime;
RESET ROLE;
