SET ROLE planext4u_booking_owner;
CREATE VIEW booking.catalog_service_discovery AS
 SELECT o.id,o.tenant_id,o.country,o.provider_id,z.postal_code
 FROM booking.offerings o JOIN booking.service_zones z ON z.offering_id=o.id WHERE o.active;
GRANT USAGE ON SCHEMA booking TO planext4u_catalog_runtime;
GRANT SELECT ON booking.catalog_service_discovery TO planext4u_catalog_runtime;
RESET ROLE;
