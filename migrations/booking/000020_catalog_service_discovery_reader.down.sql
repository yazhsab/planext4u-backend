SET ROLE planext4u_booking_owner;
DROP VIEW booking.catalog_service_discovery;
REVOKE USAGE ON SCHEMA booking FROM planext4u_catalog_runtime;
RESET ROLE;
