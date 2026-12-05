SET ROLE planext4u_commerce_owner;
DROP TRIGGER geographic_address_mutation ON commerce.customer_addresses;
DROP FUNCTION commerce.lock_geographic_address_mutation();
DROP VIEW commerce.geographic_address_authority;
RESET ROLE;
