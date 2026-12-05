SET ROLE planext4u_payment_owner;
CREATE TABLE payment.initialization_authorizations (
 payment_id uuid PRIMARY KEY REFERENCES payment.payments(id),
 expires_at timestamptz NOT NULL
);
GRANT SELECT,INSERT ON payment.initialization_authorizations TO planext4u_payment_runtime;
COMMENT ON TABLE payment.initialization_authorizations IS 'Immutable customer authorization deadline for initializing a new hosted provider session; existing initialized sessions can settle later.';
CREATE VIEW payment.hosted_initialization_authority AS
 SELECT p.id AS payment_id,p.tenant_id,p.country,p.customer_identity_id,a.expires_at
 FROM payment.initialization_authorizations a JOIN payment.payments p ON p.id=a.payment_id;
GRANT USAGE ON SCHEMA payment TO planext4u_booking_runtime;
GRANT SELECT ON payment.hosted_initialization_authority TO planext4u_booking_runtime,planext4u_wallet_runtime;
RESET ROLE;
