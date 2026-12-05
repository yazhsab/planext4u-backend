SET ROLE planext4u_commerce_owner;
REVOKE SELECT ON commerce.customer_addresses FROM planext4u_booking_runtime;
REVOKE USAGE ON SCHEMA commerce FROM planext4u_booking_runtime;
RESET ROLE;
