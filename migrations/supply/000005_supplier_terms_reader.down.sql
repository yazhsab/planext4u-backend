SET ROLE planext4u_supply_owner;
REVOKE SELECT ON supply.geographic_vendor_authority FROM planext4u_food_runtime,planext4u_booking_runtime;
RESET ROLE;
