SET ROLE planext4u_fulfillment_owner;
CREATE TABLE fulfillment.settlement_accrual_scan(
 id boolean PRIMARY KEY DEFAULT true CHECK(id),cursor_key text NOT NULL DEFAULT '',next_scan_at timestamptz NOT NULL DEFAULT '1970-01-01T00:00:00Z',updated_at timestamptz NOT NULL
);
INSERT INTO fulfillment.settlement_accrual_scan(id,updated_at) VALUES(true,now());
CREATE TABLE fulfillment.settlement_accrual_attempts(
 source_key text PRIMARY KEY,tenant_id uuid NOT NULL,country char(2) NOT NULL,source_kind text NOT NULL CHECK(source_kind IN('CATALOG','FOOD','BOOKING')),
 source_id uuid NOT NULL,account_identity_id text NOT NULL,status text NOT NULL CHECK(status IN('RETRY','REQUIRES_REVIEW','ZERO_PAYABLE','CREDITED')),
 attempt_count bigint NOT NULL DEFAULT 0 CHECK(attempt_count>=0),last_error_code text NOT NULL DEFAULT '',next_attempt_at timestamptz NOT NULL,
 ledger_entry_id uuid REFERENCES fulfillment.ledger_entries(id),created_at timestamptz NOT NULL,updated_at timestamptz NOT NULL,
 UNIQUE(tenant_id,country,source_kind,source_id,account_identity_id)
);
GRANT SELECT,UPDATE ON fulfillment.settlement_accrual_scan TO planext4u_fulfillment_runtime;
GRANT SELECT,INSERT ON fulfillment.settlement_accrual_attempts TO planext4u_fulfillment_runtime;
GRANT UPDATE(status,attempt_count,last_error_code,next_attempt_at,ledger_entry_id,updated_at) ON fulfillment.settlement_accrual_attempts TO planext4u_fulfillment_runtime;
GRANT SELECT ON fulfillment.settlement_accrual_scan,fulfillment.settlement_accrual_attempts TO planext4u_admin_runtime;
RESET ROLE;
