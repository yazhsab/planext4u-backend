SET ROLE planext4u_identity_owner;

CREATE TABLE identity.account_export_jobs (
 id uuid PRIMARY KEY,
 tenant_id text NOT NULL CHECK(length(tenant_id) BETWEEN 1 AND 128),
 country char(2) NOT NULL CHECK(country IN('IN','NG')),
 identity_id text NOT NULL CHECK(length(identity_id) BETWEEN 1 AND 128),
 create_key text NOT NULL CHECK(length(create_key) BETWEEN 16 AND 128),
 request_fingerprint char(64) NOT NULL,
 status text NOT NULL CHECK(status IN('QUEUED','RUNNING','RETRY_WAIT','AUTH_REQUIRED','READY','EXPIRED','FAILED')),
 required_datasets jsonb NOT NULL CHECK(jsonb_typeof(required_datasets)='array' AND jsonb_array_length(required_datasets) BETWEEN 1 AND 128),
 progress jsonb NOT NULL DEFAULT '{}'::jsonb CHECK(jsonb_typeof(progress)='object'),
 credential_cipher bytea,
 credential_session_id text NOT NULL CHECK(length(credential_session_id) BETWEEN 1 AND 128),
 credential_revision bigint NOT NULL DEFAULT 1 CHECK(credential_revision>0),
 lease_token uuid,
 lease_until timestamptz,
 attempts integer NOT NULL DEFAULT 0 CHECK(attempts>=0),
 next_attempt_at timestamptz,
 error_code text NOT NULL DEFAULT '',
 artifact jsonb CHECK(artifact IS NULL OR jsonb_typeof(artifact)='object'),
 artifact_cleaned_at timestamptz,
 created_at timestamptz NOT NULL,
 updated_at timestamptz NOT NULL,
 cutoff_at timestamptz NOT NULL,
 expires_at timestamptz NOT NULL,
 CHECK(cutoff_at=created_at AND expires_at>created_at),
 CHECK((lease_token IS NULL)=(lease_until IS NULL)),
 CHECK(status<>'READY' OR artifact IS NOT NULL),
 UNIQUE(tenant_id,country,identity_id,create_key)
);
CREATE INDEX account_export_owner_page ON identity.account_export_jobs(tenant_id,country,identity_id,created_at DESC,id DESC);
CREATE INDEX account_export_due ON identity.account_export_jobs(next_attempt_at,id) WHERE status IN('QUEUED','RUNNING','RETRY_WAIT');
CREATE INDEX account_export_cleanup_due ON identity.account_export_jobs(expires_at,id) WHERE artifact_cleaned_at IS NULL;

CREATE TABLE identity.account_export_commands (
 tenant_id text NOT NULL,country char(2) NOT NULL,identity_id text NOT NULL,
 operation text NOT NULL CHECK(operation IN('CREATE','RESUME')),
 idempotency_key text NOT NULL CHECK(length(idempotency_key)BETWEEN 16 AND 128),
 request_fingerprint char(64) NOT NULL,
 job_id uuid NOT NULL REFERENCES identity.account_export_jobs(id),
 created_at timestamptz NOT NULL,
 PRIMARY KEY(tenant_id,country,identity_id,operation,idempotency_key)
);
CREATE TABLE identity.account_export_events (
 id uuid PRIMARY KEY,job_id uuid NOT NULL REFERENCES identity.account_export_jobs(id),
 kind text NOT NULL,error_code text NOT NULL DEFAULT '',created_at timestamptz NOT NULL
);

CREATE FUNCTION identity.account_export_history_guard()RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
 IF TG_TABLE_NAME<>'account_export_jobs' OR TG_OP='DELETE' THEN
  RAISE EXCEPTION 'account export command metadata is immutable' USING ERRCODE='42501';
 END IF;
 IF ROW(NEW.id,NEW.tenant_id,NEW.country,NEW.identity_id,NEW.create_key,NEW.request_fingerprint,NEW.required_datasets,NEW.created_at,NEW.cutoff_at,NEW.expires_at)
  IS DISTINCT FROM ROW(OLD.id,OLD.tenant_id,OLD.country,OLD.identity_id,OLD.create_key,OLD.request_fingerprint,OLD.required_datasets,OLD.created_at,OLD.cutoff_at,OLD.expires_at)
 THEN RAISE EXCEPTION 'account export scope and original bounds are immutable' USING ERRCODE='42501';END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER account_export_jobs_guard BEFORE UPDATE OR DELETE ON identity.account_export_jobs FOR EACH ROW EXECUTE FUNCTION identity.account_export_history_guard();
CREATE TRIGGER account_export_commands_guard BEFORE UPDATE OR DELETE ON identity.account_export_commands FOR EACH ROW EXECUTE FUNCTION identity.account_export_history_guard();
CREATE TRIGGER account_export_events_guard BEFORE UPDATE OR DELETE ON identity.account_export_events FOR EACH ROW EXECUTE FUNCTION identity.account_export_history_guard();

-- A minimal current-owner Boolean for read-only owner services. It exposes no
-- session, credential, contact, device or deletion-reason data. The lock is taken
-- before a fresh query so a waiter cannot reuse a pre-revocation snapshot.
CREATE FUNCTION identity.account_export_session_current(tenant text,region text,subject text,session_ref text)
RETURNS boolean LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
 IF current_setting('transaction_isolation')<>'read committed' OR region NOT IN('IN','NG') THEN RETURN false;END IF;
 PERFORM pg_advisory_xact_lock_shared(hashtextextended('commercialgeo:'||tenant,0));
 RETURN EXISTS(SELECT 1 FROM identity.sessions s JOIN identity.identities i ON i.id=s.identity_id AND i.tenant_id=s.tenant_id
  WHERE s.id=session_ref AND s.tenant_id=tenant AND s.country=region AND s.identity_id=subject
   AND s.revoked_at IS NULL AND s.refresh_expires_at>clock_timestamp() AND i.disabled_at IS NULL
   AND NOT EXISTS(SELECT 1 FROM identity.account_deletion_requests d WHERE d.identity_id=i.id
    AND(d.status='COMPLETED' OR d.status='SCHEDULED' AND d.effective_at<=clock_timestamp())));
END $$;
REVOKE ALL ON FUNCTION identity.account_export_session_current(text,text,text,text) FROM PUBLIC;
GRANT USAGE ON SCHEMA identity TO planext4u_catalog_runtime,planext4u_media_runtime,planext4u_notification_runtime,planext4u_support_runtime,
 planext4u_commerce_runtime,planext4u_inventory_runtime,planext4u_payment_runtime,planext4u_ordering_runtime,planext4u_wallet_runtime,
 planext4u_booking_runtime,planext4u_food_runtime,planext4u_supply_runtime,planext4u_fulfillment_runtime,planext4u_local_verticals_runtime,
 planext4u_social_runtime,planext4u_emergency_runtime,planext4u_bankverification_runtime,planext4u_admin_runtime;
GRANT EXECUTE ON FUNCTION identity.account_export_session_current(text,text,text,text) TO planext4u_identity_runtime,
 planext4u_catalog_runtime,planext4u_media_runtime,planext4u_notification_runtime,planext4u_support_runtime,
 planext4u_commerce_runtime,planext4u_inventory_runtime,planext4u_payment_runtime,planext4u_ordering_runtime,planext4u_wallet_runtime,
 planext4u_booking_runtime,planext4u_food_runtime,planext4u_supply_runtime,planext4u_fulfillment_runtime,planext4u_local_verticals_runtime,
 planext4u_social_runtime,planext4u_emergency_runtime,planext4u_bankverification_runtime,planext4u_admin_runtime;
GRANT SELECT,INSERT ON identity.account_export_jobs,identity.account_export_commands,identity.account_export_events TO planext4u_identity_runtime;
GRANT UPDATE(status,progress,credential_cipher,credential_session_id,credential_revision,lease_token,lease_until,attempts,next_attempt_at,error_code,artifact,artifact_cleaned_at,updated_at)
 ON identity.account_export_jobs TO planext4u_identity_runtime;
RESET ROLE;
