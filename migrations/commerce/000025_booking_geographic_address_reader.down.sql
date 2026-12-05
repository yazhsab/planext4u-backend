SET ROLE planext4u_commerce_owner;
REVOKE SELECT ON commerce.geographic_address_authority FROM planext4u_booking_runtime;
RESET ROLE;
