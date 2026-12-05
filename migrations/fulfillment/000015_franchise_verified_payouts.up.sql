SET ROLE planext4u_fulfillment_owner;
CREATE TABLE fulfillment.franchise_payouts (
 id uuid PRIMARY KEY, tenant_id uuid NOT NULL, country char(2) NOT NULL,
 holder_id uuid NOT NULL, bank_reference text NOT NULL,
 verification_id uuid NOT NULL, provider_verification_id text NOT NULL,
 destination_reference text NOT NULL, expected_holder_name text NOT NULL,
 amount_minor bigint NOT NULL CHECK(amount_minor BETWEEN 1 AND 9007199254740991),
 currency char(3) NOT NULL, revision bigint NOT NULL DEFAULT 1 CHECK(revision>0),
 status text NOT NULL CHECK(status IN('QUEUED','DISPATCHING','UNKNOWN','PENDING','PAID','FAILED','CANCELLED','REQUIRES_REVIEW')),
 provider_reference text, settlement_reference text,
 provider_sequence bigint NOT NULL DEFAULT 0 CHECK(provider_sequence>=0),
 verified_paid_minor bigint NOT NULL DEFAULT 0 CHECK(verified_paid_minor=0 OR verified_paid_minor=amount_minor),
 requires_reconciliation boolean NOT NULL DEFAULT false,
 provider_receipt_hash text, attempt_count bigint NOT NULL DEFAULT 0 CHECK(attempt_count>=0),
 dispatch_started_at timestamptz, lease_token uuid, lease_until timestamptz,
 next_attempt_at timestamptz NOT NULL, created_at timestamptz NOT NULL, updated_at timestamptz NOT NULL,
 UNIQUE(tenant_id,country,id), CHECK(status<>'PAID' OR (provider_reference IS NOT NULL AND settlement_reference IS NOT NULL AND provider_sequence>0))
);
CREATE UNIQUE INDEX franchise_payout_provider_reference ON fulfillment.franchise_payouts(provider_reference) WHERE provider_reference IS NOT NULL;
CREATE INDEX franchise_payout_holder ON fulfillment.franchise_payouts(tenant_id,country,holder_id,currency,created_at DESC,id);
CREATE INDEX franchise_payout_work ON fulfillment.franchise_payouts(next_attempt_at,id) WHERE status IN('QUEUED','DISPATCHING','UNKNOWN','PENDING');
CREATE TABLE fulfillment.franchise_payout_receipts (
 payout_id uuid NOT NULL REFERENCES fulfillment.franchise_payouts(id),
 sequence bigint NOT NULL CHECK(sequence>0), receipt_id text NOT NULL,
 receipt_hash text NOT NULL,receipt jsonb NOT NULL CHECK(jsonb_typeof(receipt)='object'),status text NOT NULL CHECK(status IN('PENDING','SUCCEEDED','FAILED')),
 received_at timestamptz NOT NULL, PRIMARY KEY(payout_id,sequence), UNIQUE(receipt_id)
);
CREATE TABLE fulfillment.franchise_payout_commands (
 change_id text PRIMARY KEY, tenant_id uuid NOT NULL,country char(2) NOT NULL,
 requested_by uuid NOT NULL,approved_by uuid NOT NULL,action text NOT NULL,target_id uuid NOT NULL,
 fingerprint text NOT NULL,reason text NOT NULL,created_at timestamptz NOT NULL,
 CHECK(requested_by<>approved_by)
);
CREATE TABLE fulfillment.franchise_payout_anomalies (
 id uuid PRIMARY KEY,payout_id uuid NOT NULL REFERENCES fulfillment.franchise_payouts(id),
 receipt_hash text NOT NULL,reason text NOT NULL,created_at timestamptz NOT NULL,
 UNIQUE(payout_id,receipt_hash)
);
GRANT SELECT,INSERT ON fulfillment.franchise_payouts TO planext4u_admin_runtime;
GRANT UPDATE(status,revision,provider_reference,settlement_reference,provider_sequence,provider_receipt_hash,
 verified_paid_minor,requires_reconciliation,attempt_count,dispatch_started_at,lease_token,lease_until,next_attempt_at,updated_at)
 ON fulfillment.franchise_payouts TO planext4u_admin_runtime;
GRANT SELECT,INSERT ON fulfillment.franchise_payout_receipts,fulfillment.franchise_payout_commands,fulfillment.franchise_payout_anomalies TO planext4u_admin_runtime;
CREATE INDEX franchise_source_batch ON fulfillment.franchise_source_claims(tenant_id,country,batch_id);
RESET ROLE;
