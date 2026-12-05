SET ROLE planext4u_fulfillment_owner;
DO $$ BEGIN IF EXISTS(SELECT 1 FROM fulfillment.qcommerce_seed_authorizations) THEN RAISE EXCEPTION 'governed dispatch/earning and encrypted OTP history require archival before rollback';END IF;END $$;
DROP VIEW fulfillment.settlement_task_origins,fulfillment.settlement_delivered_rider_sources;
DROP TABLE fulfillment.qcommerce_otp_reissues,fulfillment.qcommerce_customer_otp_outbox,fulfillment.qcommerce_task_otps,fulfillment.qcommerce_seed_authorizations;
RESET ROLE;
