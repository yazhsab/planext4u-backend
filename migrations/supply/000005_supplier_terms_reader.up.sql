SET ROLE planext4u_supply_owner;
GRANT USAGE ON SCHEMA supply TO planext4u_food_runtime,planext4u_booking_runtime;
GRANT SELECT ON supply.geographic_vendor_authority TO planext4u_food_runtime,planext4u_booking_runtime;
RESET ROLE;
