SET ROLE planext4u_media_owner;
SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));
SELECT pg_advisory_xact_lock(hashtextextended('media-delivery-photo-storage-schema',0));

CREATE TABLE media.terminal_photo_restore_reconciliations (
    asset_id uuid PRIMARY KEY,
    tenant_id uuid NOT NULL,
    country text NOT NULL CHECK (country='IN'),
    namespace_id uuid NOT NULL,
    owner_id uuid NOT NULL,
    task_id uuid NOT NULL,
    restore_id uuid NOT NULL,
    checkpoint_sha256 text NOT NULL,
    evidence_sha256 text NOT NULL,
    verification_sha256 text NOT NULL,
    terminal_state text NOT NULL CHECK (terminal_state IN ('EXPIRED','REJECTED')),
    asset_revision bigint NOT NULL CHECK (asset_revision IN (2,3)),
    closed_at timestamptz NOT NULL CHECK (isfinite(closed_at)),
    provider_observed_at timestamptz NOT NULL CHECK (isfinite(provider_observed_at) AND provider_observed_at>=closed_at),
    reconciled_at timestamptz NOT NULL DEFAULT clock_timestamp() CHECK (isfinite(reconciled_at)),
    CHECK (checkpoint_sha256 ~ '^[a-f0-9]{64}$' AND evidence_sha256 ~ '^[a-f0-9]{64}$'
        AND verification_sha256 ~ '^[a-f0-9]{64}$'
        AND repeat('0',64)<>ALL(ARRAY[checkpoint_sha256,evidence_sha256,verification_sha256]))
);
CREATE INDEX terminal_photo_restore_reconciliation_scope_idx
    ON media.terminal_photo_restore_reconciliations(tenant_id,country,namespace_id,asset_id);
REVOKE ALL ON media.terminal_photo_restore_reconciliations
    FROM PUBLIC,planext4u_media_runtime,planext4u_admin_runtime,planext4u_media_bound_photo_erasure_runtime;

CREATE FUNCTION media.protect_terminal_photo_restore_reconciliation()
RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
    RAISE SQLSTATE 'P4M01' USING MESSAGE='terminal delivery photo restore reconciliation is immutable';
END $$;
REVOKE ALL ON FUNCTION media.protect_terminal_photo_restore_reconciliation() FROM PUBLIC;
CREATE TRIGGER terminal_photo_restore_immutable BEFORE UPDATE OR DELETE ON media.terminal_photo_restore_reconciliations
    FOR EACH ROW EXECUTE FUNCTION media.protect_terminal_photo_restore_reconciliation();
CREATE TRIGGER terminal_photo_restore_no_truncate BEFORE TRUNCATE ON media.terminal_photo_restore_reconciliations
    FOR EACH STATEMENT EXECUTE FUNCTION media.protect_terminal_photo_restore_reconciliation();
ALTER TABLE media.terminal_photo_restore_reconciliations ENABLE ALWAYS TRIGGER terminal_photo_restore_immutable;
ALTER TABLE media.terminal_photo_restore_reconciliations ENABLE ALWAYS TRIGGER terminal_photo_restore_no_truncate;

-- The required-scope gate also covers terminal-only histories. A restored
-- database with these receipts cannot be started with an omitted photo pin.
CREATE OR REPLACE FUNCTION media.bound_delivery_photo_restore_required_scopes()
RETURNS TABLE(tenant_id uuid,country text,namespace_id uuid)
LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT original.tenant_id,original.country,n.namespace_id
    FROM media.bound_delivery_photo_erasure_namespaces n
    JOIN media.delivery_photo_storage_namespaces original ON original.id=n.namespace_id
    WHERE n.enabled
    UNION
    SELECT r.tenant_id,r.country,r.namespace_id FROM media.bound_delivery_photo_erasure_requests r
    UNION
    SELECT s.tenant_id,s.country,s.namespace_id FROM media.bound_delivery_photo_restore_sessions s
    UNION
    SELECT t.tenant_id,t.country,t.namespace_id FROM media.terminal_photo_restore_reconciliations t;
$$;
RESET ROLE;
