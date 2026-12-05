SET ROLE planext4u_fulfillment_owner;
ALTER TABLE fulfillment.ledger_entries
 ADD COLUMN source_kind text NOT NULL DEFAULT '' CHECK(source_kind IN('','CATALOG','FOOD','BOOKING','RIDER_TASK')),
 ADD COLUMN source_snapshot jsonb NOT NULL DEFAULT '{}' CHECK(jsonb_typeof(source_snapshot)='object'),
 ADD COLUMN source_fingerprint text NOT NULL DEFAULT '' CHECK(source_fingerprint='' OR source_fingerprint ~ '^[a-f0-9]{64}$');
CREATE UNIQUE INDEX settlement_canonical_earning ON fulfillment.ledger_entries(tenant_id,country,account_identity_id,source_kind,reference_id) WHERE source_kind<>'';
REVOKE UPDATE,DELETE ON fulfillment.ledger_entries FROM planext4u_fulfillment_runtime;
CREATE TABLE fulfillment.rider_earning_terms(
 tenant_id uuid NOT NULL,country char(2) NOT NULL,task_id uuid NOT NULL REFERENCES fulfillment.delivery_tasks(id),rider_identity_id uuid NOT NULL,
 assignment_revision bigint NOT NULL CHECK(assignment_revision>0),earning_minor bigint NOT NULL CHECK(earning_minor BETWEEN 1 AND 9007199254740991),currency char(3) NOT NULL,
 commission_basis_points integer NOT NULL CHECK(commission_basis_points BETWEEN 0 AND 10000),tax_basis_points integer NOT NULL CHECK(tax_basis_points BETWEEN 0 AND 10000),
 policy_version text NOT NULL,settlement_cooling_seconds integer NOT NULL CHECK(settlement_cooling_seconds BETWEEN 0 AND 2592000),accepted_at timestamptz NOT NULL,
 source_snapshot jsonb NOT NULL CHECK(jsonb_typeof(source_snapshot)='object'),source_fingerprint char(64) NOT NULL,
 PRIMARY KEY(task_id,assignment_revision)
);
ALTER TABLE fulfillment.payouts ADD CONSTRAINT settlement_payout_scope_amount UNIQUE(id,tenant_id,country,account_identity_id,amount_minor,currency);
CREATE TABLE fulfillment.settlement_payout_transfers(
 payout_id uuid PRIMARY KEY,tenant_id uuid NOT NULL,country char(2) NOT NULL,account_identity_id uuid NOT NULL,application_role text NOT NULL CHECK(application_role IN('VENDOR','RIDER')),
 amount_minor bigint NOT NULL CHECK(amount_minor BETWEEN 1 AND 9007199254740991),currency char(3) NOT NULL,
 bank_reference text NOT NULL,verification_id uuid NOT NULL,provider_verification_id text NOT NULL,destination_reference text NOT NULL,expected_holder_name text NOT NULL,
 funding_fingerprint char(64) NOT NULL,
 status text NOT NULL CHECK(status IN('RESERVED','QUEUED','DISPATCHING','UNKNOWN','PENDING','PAID','FAILED','CANCELLED','REQUIRES_REVIEW')),
 provider_reference text,settlement_reference text,provider_sequence bigint NOT NULL DEFAULT 0 CHECK(provider_sequence>=0),provider_receipt_hash text,
 verified_paid_minor bigint NOT NULL DEFAULT 0 CHECK(verified_paid_minor=0 OR verified_paid_minor=amount_minor),requires_reconciliation boolean NOT NULL DEFAULT false,
 dispatch_started_at timestamptz,lease_token uuid,lease_until timestamptz,next_attempt_at timestamptz NOT NULL,created_at timestamptz NOT NULL,updated_at timestamptz NOT NULL,
 FOREIGN KEY(payout_id,tenant_id,country,account_identity_id,amount_minor,currency) REFERENCES fulfillment.payouts(id,tenant_id,country,account_identity_id,amount_minor,currency),
 CHECK(status<>'PAID' OR(provider_reference IS NOT NULL AND settlement_reference IS NOT NULL AND provider_sequence>0 AND verified_paid_minor=amount_minor))
);
CREATE UNIQUE INDEX settlement_provider_reference ON fulfillment.settlement_payout_transfers(provider_reference) WHERE provider_reference IS NOT NULL;
CREATE INDEX settlement_pending_work ON fulfillment.settlement_payout_transfers(next_attempt_at,payout_id) WHERE status IN('QUEUED','DISPATCHING','UNKNOWN','PENDING');
CREATE TABLE fulfillment.settlement_payout_receipts(
 payout_id uuid NOT NULL REFERENCES fulfillment.settlement_payout_transfers(payout_id),sequence bigint NOT NULL CHECK(sequence>0),receipt_id text NOT NULL UNIQUE,
 receipt_hash char(64) NOT NULL,receipt jsonb NOT NULL CHECK(jsonb_typeof(receipt)='object'),status text NOT NULL CHECK(status IN('PENDING','SUCCEEDED','FAILED')),received_at timestamptz NOT NULL,
 PRIMARY KEY(payout_id,sequence)
);
CREATE TABLE fulfillment.settlement_payout_commands(
 change_id text PRIMARY KEY,tenant_id uuid NOT NULL,country char(2) NOT NULL,requested_by uuid NOT NULL,approved_by uuid NOT NULL CHECK(requested_by<>approved_by),
 action text NOT NULL,target_id uuid NOT NULL,fingerprint char(64) NOT NULL,reason text NOT NULL,created_at timestamptz NOT NULL
);
CREATE TABLE fulfillment.settlement_payout_anomalies(
 id uuid PRIMARY KEY,payout_id uuid NOT NULL REFERENCES fulfillment.settlement_payout_transfers(payout_id),receipt_hash char(64) NOT NULL,reason text NOT NULL,created_at timestamptz NOT NULL,
 UNIQUE(payout_id,receipt_hash)
);
CREATE VIEW fulfillment.payout_provider_reference_registry AS
 SELECT 'FRANCHISE'::text domain,id payout_id,'TRANSFER'::text kind,provider_reference reference FROM fulfillment.franchise_payouts WHERE provider_reference IS NOT NULL
 UNION ALL SELECT 'FRANCHISE',payout_id,'RECEIPT',receipt_id FROM fulfillment.franchise_payout_receipts
 UNION ALL SELECT 'FRANCHISE',id,'SETTLEMENT',settlement_reference FROM fulfillment.franchise_payouts WHERE settlement_reference IS NOT NULL
 UNION ALL SELECT 'SETTLEMENT',payout_id,'TRANSFER',provider_reference FROM fulfillment.settlement_payout_transfers WHERE provider_reference IS NOT NULL
 UNION ALL SELECT 'SETTLEMENT',payout_id,'RECEIPT',receipt_id FROM fulfillment.settlement_payout_receipts
 UNION ALL SELECT 'SETTLEMENT',payout_id,'SETTLEMENT',settlement_reference FROM fulfillment.settlement_payout_transfers WHERE settlement_reference IS NOT NULL
 UNION ALL SELECT 'LEGACY_SETTLEMENT',id,'TRANSFER',provider_reference FROM fulfillment.payouts p WHERE provider_reference IS NOT NULL AND NOT EXISTS(SELECT 1 FROM fulfillment.settlement_payout_transfers t WHERE t.payout_id=p.id);
GRANT SELECT ON fulfillment.payout_provider_reference_registry TO planext4u_fulfillment_runtime,planext4u_admin_runtime;
GRANT SELECT,INSERT ON fulfillment.rider_earning_terms,fulfillment.settlement_payout_transfers,fulfillment.settlement_payout_receipts,fulfillment.settlement_payout_commands,fulfillment.settlement_payout_anomalies TO planext4u_fulfillment_runtime,planext4u_admin_runtime;
GRANT UPDATE(status,provider_reference,settlement_reference,provider_sequence,provider_receipt_hash,verified_paid_minor,requires_reconciliation,dispatch_started_at,lease_token,lease_until,next_attempt_at,updated_at) ON fulfillment.settlement_payout_transfers TO planext4u_fulfillment_runtime,planext4u_admin_runtime;
GRANT SELECT ON fulfillment.ledger_entries,fulfillment.payouts,fulfillment.payout_entry_claims,fulfillment.rider_profiles TO planext4u_admin_runtime;
GRANT DELETE ON fulfillment.payout_entry_claims TO planext4u_admin_runtime;
GRANT UPDATE(revision,status,first_approver_identity_id,second_approver_identity_id,provider_reference,attempt_count,updated_at) ON fulfillment.payouts TO planext4u_admin_runtime;
RESET ROLE;
