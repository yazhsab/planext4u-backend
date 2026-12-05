SET ROLE planext4u_commerce_owner;
GRANT USAGE ON SCHEMA commerce TO planext4u_booking_runtime;
GRANT SELECT ON commerce.customer_addresses TO planext4u_booking_runtime;
RESET ROLE;
