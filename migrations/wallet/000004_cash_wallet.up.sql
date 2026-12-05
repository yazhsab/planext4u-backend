SET ROLE planext4u_wallet_owner;
CREATE TABLE wallet.cash_accounts (
 tenant_id uuid NOT NULL,country char(2) NOT NULL,customer_identity_id uuid NOT NULL,currency char(3) NOT NULL,
 balance_minor bigint NOT NULL DEFAULT 0 CHECK(balance_minor BETWEEN -9007199254740991 AND 9007199254740991),
 revision bigint NOT NULL DEFAULT 0 CHECK(revision>=0),updated_at timestamptz NOT NULL,
 PRIMARY KEY(tenant_id,country,customer_identity_id,currency),
 CHECK((country='IN' AND currency='INR') OR (country='NG' AND currency='NGN'))
);
CREATE TABLE wallet.cash_topup_intents (
 id uuid PRIMARY KEY,tenant_id uuid NOT NULL,country char(2) NOT NULL,customer_identity_id uuid NOT NULL,
 idempotency_key text NOT NULL,fingerprint char(64) NOT NULL,amount_minor bigint NOT NULL CHECK(amount_minor BETWEEN 1 AND 9007199254740991),currency char(3) NOT NULL,
 payment_method text NOT NULL CHECK(payment_method IN ('RAZORPAY','PAYSTACK')),payment_id uuid UNIQUE,
 state text NOT NULL CHECK(state IN ('AUTHORIZED','PAYMENT_PENDING','CREDITED','EXPIRED','CANCELLED','FAILED','REFUND_PENDING','REFUNDED','REQUIRES_REVIEW')),
 credited_minor bigint NOT NULL DEFAULT 0 CHECK(credited_minor>=0),refunded_minor bigint NOT NULL DEFAULT 0 CHECK(refunded_minor>=0),
 refund_authorized_minor bigint NOT NULL DEFAULT 0 CHECK(refund_authorized_minor>=0),
 expires_at timestamptz NOT NULL,next_attempt_at timestamptz,created_at timestamptz NOT NULL,updated_at timestamptz NOT NULL,
 UNIQUE(tenant_id,country,customer_identity_id,idempotency_key),
 CHECK((credited_minor=0 OR credited_minor=amount_minor) AND refunded_minor<=amount_minor AND refund_authorized_minor<=amount_minor),
 CHECK(credited_minor=0 OR refund_authorized_minor=0),
 CHECK((country='IN' AND currency='INR') OR (country='NG' AND currency='NGN'))
);
CREATE INDEX cash_topups_due ON wallet.cash_topup_intents(next_attempt_at,id) WHERE next_attempt_at IS NOT NULL;
CREATE TABLE wallet.cash_reservations (
 id uuid PRIMARY KEY,tenant_id uuid NOT NULL,country char(2) NOT NULL,customer_identity_id uuid NOT NULL,currency char(3) NOT NULL,
 source_kind text NOT NULL,source_reference text NOT NULL,amount_minor bigint NOT NULL CHECK(amount_minor>0),
 state text NOT NULL CHECK(state IN ('RESERVED','COMMITTED','RELEASED')),created_at timestamptz NOT NULL,updated_at timestamptz NOT NULL,
 UNIQUE(tenant_id,country,customer_identity_id,source_kind,source_reference),
 FOREIGN KEY(tenant_id,country,customer_identity_id,currency) REFERENCES wallet.cash_accounts(tenant_id,country,customer_identity_id,currency)
);
CREATE INDEX cash_reservations_owner ON wallet.cash_reservations(tenant_id,country,customer_identity_id,currency,state);
CREATE TABLE wallet.cash_ledger_entries (
 id uuid PRIMARY KEY,tenant_id uuid NOT NULL,country char(2) NOT NULL,customer_identity_id uuid NOT NULL,currency char(3) NOT NULL,
 sequence bigserial UNIQUE NOT NULL,entry_type text NOT NULL CHECK(entry_type IN ('FUNDING','DEBIT','REFUND','FUNDING_REVERSAL')),
 delta_minor bigint NOT NULL CHECK(delta_minor<>0),balance_after_minor bigint NOT NULL,
 source_kind text NOT NULL,source_reference text NOT NULL,
 topup_id uuid REFERENCES wallet.cash_topup_intents(id),reservation_id uuid UNIQUE REFERENCES wallet.cash_reservations(id),
 debit_entry_id uuid REFERENCES wallet.cash_ledger_entries(id),created_at timestamptz NOT NULL,
 FOREIGN KEY(tenant_id,country,customer_identity_id,currency) REFERENCES wallet.cash_accounts(tenant_id,country,customer_identity_id,currency),
 CHECK((entry_type='FUNDING' AND delta_minor>0 AND topup_id IS NOT NULL AND reservation_id IS NULL AND debit_entry_id IS NULL) OR
 (entry_type='FUNDING_REVERSAL' AND delta_minor<0 AND topup_id IS NOT NULL AND reservation_id IS NULL AND debit_entry_id IS NULL) OR
 (entry_type='DEBIT' AND delta_minor<0 AND reservation_id IS NOT NULL AND topup_id IS NULL AND debit_entry_id IS NULL) OR
 (entry_type='REFUND' AND delta_minor>0 AND debit_entry_id IS NOT NULL AND reservation_id IS NULL AND topup_id IS NULL))
);
CREATE UNIQUE INDEX cash_one_funding_credit ON wallet.cash_ledger_entries(topup_id) WHERE entry_type='FUNDING';
CREATE INDEX cash_ledger_owner ON wallet.cash_ledger_entries(tenant_id,country,customer_identity_id,currency,sequence DESC);
CREATE INDEX cash_refund_debit ON wallet.cash_ledger_entries(debit_entry_id) WHERE entry_type='REFUND';
CREATE TABLE wallet.cash_commands (
 tenant_id uuid NOT NULL,country char(2) NOT NULL,customer_identity_id uuid NOT NULL,
 idempotency_key text NOT NULL,fingerprint char(64) NOT NULL,result jsonb NOT NULL,created_at timestamptz NOT NULL,
 PRIMARY KEY(tenant_id,country,customer_identity_id,idempotency_key)
);
CREATE VIEW wallet.cash_funding_refund_authorizations AS
 SELECT payment_id,tenant_id,country,customer_identity_id,refund_authorized_minor AS amount_minor,currency,
 'cash-topup-'||id::text AS expected_order_reference
 FROM wallet.cash_topup_intents WHERE state='REFUND_PENDING' AND credited_minor=0 AND refund_authorized_minor>0;
GRANT SELECT,INSERT ON wallet.cash_accounts,wallet.cash_topup_intents,wallet.cash_reservations,wallet.cash_ledger_entries,wallet.cash_commands TO planext4u_wallet_runtime;
GRANT UPDATE(balance_minor,revision,updated_at) ON wallet.cash_accounts TO planext4u_wallet_runtime;
GRANT UPDATE(payment_id,state,credited_minor,refunded_minor,refund_authorized_minor,next_attempt_at,updated_at) ON wallet.cash_topup_intents TO planext4u_wallet_runtime;
GRANT UPDATE(state,updated_at) ON wallet.cash_reservations TO planext4u_wallet_runtime;
GRANT USAGE,SELECT ON SEQUENCE wallet.cash_ledger_entries_sequence_seq TO planext4u_wallet_runtime;
GRANT USAGE ON SCHEMA wallet TO planext4u_payment_runtime;
GRANT SELECT ON wallet.cash_funding_refund_authorizations TO planext4u_payment_runtime;
COMMENT ON TABLE wallet.cash_accounts IS 'Spendable currency liability, separate from reward points. Negative balances record verified funding-reversal debt; no funds are minted by an operator flag.';
RESET ROLE;
