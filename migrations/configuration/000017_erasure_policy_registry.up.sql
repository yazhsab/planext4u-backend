SET ROLE planext4u_configuration_owner;

CREATE TABLE configuration.erasure_registry_versions (
    tenant_id uuid NOT NULL,
    jurisdiction text NOT NULL CHECK (jurisdiction IN ('IN', 'NG', 'GLOBAL')),
    kind text NOT NULL CHECK (kind IN ('POLICY', 'HOLD', 'EVIDENCE')),
    entity_id text NOT NULL,
    revision bigint NOT NULL CHECK (revision > 0),
    active boolean NOT NULL,
    subject_id text NOT NULL,
    field_id text NOT NULL,
    evidence_id text NOT NULL,
    terms jsonb NOT NULL CHECK (jsonb_typeof(terms) = 'object'),
    change_id text NOT NULL UNIQUE,
    fingerprint char(64) NOT NULL,
    action text NOT NULL,
    issuing_country text NOT NULL CHECK (issuing_country IN ('IN', 'NG')),
    requested_by text NOT NULL,
    approved_by text NOT NULL CHECK (requested_by <> approved_by),
    created_at timestamptz NOT NULL,
    CHECK (jurisdiction = 'GLOBAL' OR jurisdiction = issuing_country),
    CHECK ((kind = 'HOLD' AND subject_id <> '' AND field_id <> '') OR
           (kind <> 'HOLD' AND subject_id = '' AND field_id = '')),
    PRIMARY KEY (tenant_id, jurisdiction, kind, entity_id, revision)
);

CREATE TABLE configuration.erasure_registry_heads (
    tenant_id uuid NOT NULL,
    jurisdiction text NOT NULL,
    kind text NOT NULL,
    entity_id text NOT NULL,
    revision bigint NOT NULL,
    PRIMARY KEY (tenant_id, jurisdiction, kind, entity_id),
    FOREIGN KEY (tenant_id, jurisdiction, kind, entity_id, revision)
      REFERENCES configuration.erasure_registry_versions (tenant_id, jurisdiction, kind, entity_id, revision)
);

CREATE INDEX erasure_registry_subject_holds
ON configuration.erasure_registry_versions (tenant_id, subject_id, jurisdiction, field_id)
WHERE kind = 'HOLD' AND active;

GRANT SELECT, INSERT ON configuration.erasure_registry_versions, configuration.erasure_registry_heads TO planext4u_admin_runtime;
GRANT UPDATE (revision) ON configuration.erasure_registry_heads TO planext4u_admin_runtime;
COMMENT ON TABLE configuration.erasure_registry_versions IS
    'Append-only governed policy, evidence-reference and hold revisions. Platform review is not verification of legal approval. No erasure execution or retention period is authorized by these records.';
RESET ROLE;
