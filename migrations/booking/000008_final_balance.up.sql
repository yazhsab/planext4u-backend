SET ROLE planext4u_booking_owner;
CREATE TABLE booking.final_balance_intents (
 id uuid PRIMARY KEY, authorization_sequence bigserial UNIQUE NOT NULL,
 tenant_id uuid NOT NULL, country char(2) NOT NULL,
 customer_identity_id uuid NOT NULL, booking_id uuid NOT NULL REFERENCES booking.bookings(id),
 idempotency_key varchar(128) NOT NULL, fingerprint char(64) NOT NULL,
 authorized_revision bigint NOT NULL CHECK(authorized_revision>0),
 original_payment_id uuid NOT NULL, original_payment_method text NOT NULL,
 price_minor bigint NOT NULL CHECK(price_minor>0 AND price_minor<=9007199254740991),
 advance_minor bigint NOT NULL CHECK(advance_minor>0),
 amount_minor bigint NOT NULL CHECK(amount_minor>0), currency char(3) NOT NULL,
 payment_method text NOT NULL CHECK(payment_method IN ('RAZORPAY','PAYSTACK')),
 state text NOT NULL CHECK(state IN ('AUTHORIZED','PAYMENT_PENDING','SETTLED','CANCEL_PENDING','CANCELLED','EXPIRED','FAILED','REFUND_PENDING','LATE_REFUND_PENDING','REFUNDED','REVIEW_REQUIRED')),
 payment_id uuid UNIQUE, expires_at timestamptz NOT NULL,
 next_attempt_at timestamptz, created_at timestamptz NOT NULL, updated_at timestamptz NOT NULL,
 CHECK(advance_minor < price_minor AND amount_minor=price_minor-advance_minor),
 UNIQUE(tenant_id,country,customer_identity_id,idempotency_key)
);
CREATE UNIQUE INDEX final_balance_one_active ON booking.final_balance_intents(tenant_id,country,booking_id)
 WHERE state NOT IN ('CANCELLED','EXPIRED','FAILED','REFUNDED','LATE_REFUND_PENDING');
CREATE INDEX final_balance_due ON booking.final_balance_intents(next_attempt_at,id) WHERE next_attempt_at IS NOT NULL;
CREATE INDEX final_balance_original_payment ON booking.final_balance_intents(original_payment_id);
CREATE INDEX final_balance_customer_booking ON booking.final_balance_intents(tenant_id,country,customer_identity_id,booking_id,authorization_sequence DESC);
CREATE VIEW booking.franchise_final_balance_receipts AS
 SELECT booking_id,tenant_id,country,customer_identity_id,payment_id,amount_minor,currency,payment_method,
 original_payment_id,original_payment_method,price_minor,advance_minor,
 'booking-balance-' || id::text AS expected_order_reference
 FROM booking.final_balance_intents WHERE state='SETTLED' AND payment_id IS NOT NULL;
GRANT SELECT,INSERT ON booking.final_balance_intents TO planext4u_booking_runtime;
GRANT USAGE,SELECT ON SEQUENCE booking.final_balance_intents_authorization_sequence_seq TO planext4u_booking_runtime;
GRANT UPDATE(state,payment_id,next_attempt_at,updated_at) ON booking.final_balance_intents TO planext4u_booking_runtime;
GRANT SELECT ON booking.franchise_final_balance_receipts TO planext4u_admin_runtime;
COMMENT ON TABLE booking.final_balance_intents IS 'Customer-authorized immutable remainder terms precede provider initialization. A payment receipt, never an operator flag, establishes settlement. Cancelled intents remain to compensate late captures.';
RESET ROLE;
