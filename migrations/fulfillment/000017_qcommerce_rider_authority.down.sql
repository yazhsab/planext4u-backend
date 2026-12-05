SET ROLE planext4u_fulfillment_owner;
DROP TRIGGER qcommerce_rider_mutation ON fulfillment.rider_profiles;
DROP FUNCTION fulfillment.lock_qcommerce_rider_mutation();
DROP VIEW fulfillment.qcommerce_rider_authority;
RESET ROLE;
