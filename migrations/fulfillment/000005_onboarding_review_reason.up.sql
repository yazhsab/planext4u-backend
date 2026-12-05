SET ROLE planext4u_fulfillment_owner;
ALTER TABLE fulfillment.rider_profiles ADD COLUMN review_reason text CHECK (char_length(review_reason)<=500);
RESET ROLE;
