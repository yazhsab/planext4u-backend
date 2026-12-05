SET ROLE planext4u_booking_owner;
CREATE TABLE booking.hold_price_quotes(
 hold_id uuid PRIMARY KEY REFERENCES booking.slot_holds(id),tenant_id uuid NOT NULL,country char(2) NOT NULL,customer_identity_id uuid NOT NULL,
 offering_id uuid NOT NULL,offering_revision bigint NOT NULL CHECK(offering_revision>0),fingerprint char(64) NOT NULL,
 snapshot jsonb NOT NULL CHECK(jsonb_typeof(snapshot)='object'),created_at timestamptz NOT NULL
);
GRANT SELECT,INSERT ON booking.hold_price_quotes TO planext4u_booking_runtime;
COMMENT ON TABLE booking.hold_price_quotes IS 'Immutable scoped hold price and offering revision. New monetary/point authorizations echo the reviewed fingerprint; a current offering change cannot silently raise a wallet charge.';
RESET ROLE;
