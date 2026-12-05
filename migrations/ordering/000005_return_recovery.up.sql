SET ROLE planext4u_ordering_owner;
CREATE TABLE ordering.return_compensations (
 return_id uuid PRIMARY KEY REFERENCES ordering.return_cases(id),
 order_id uuid NOT NULL REFERENCES ordering.orders(id),
 tenant_id uuid NOT NULL,
 country char(2) NOT NULL CHECK(country ~ '^[A-Z]{2}$'),
 customer_identity_id uuid NOT NULL,
 attempts integer NOT NULL DEFAULT 0 CHECK(attempts>=0),
 next_attempt_at timestamptz NOT NULL,
 lease_until timestamptz,
 lease_token uuid,
 completed_at timestamptz,
 created_at timestamptz NOT NULL
);
CREATE INDEX ordering_return_recovery_due_idx ON ordering.return_compensations(next_attempt_at,created_at) WHERE completed_at IS NULL;
GRANT SELECT,INSERT,UPDATE ON ordering.return_compensations TO planext4u_ordering_runtime;
RESET ROLE;
