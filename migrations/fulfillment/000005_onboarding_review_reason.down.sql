SET ROLE planext4u_fulfillment_owner;
ALTER TABLE fulfillment.rider_profiles DROP COLUMN review_reason;
RESET ROLE;
