SET ROLE planext4u_commerce_owner;

-- Separate authority from legacy commerce.promotions and vendor BOOST drafts.
-- No existing offer is silently adopted or activated by this migration.
CREATE TABLE commerce.promotion_campaign_heads (
 id uuid PRIMARY KEY, tenant_id uuid NOT NULL,
 country text NOT NULL CHECK(country IN('IN','NG')),
 code text NOT NULL CHECK(code~'^[A-Z0-9][A-Z0-9_-]{2,31}$'),
 revision bigint NOT NULL CHECK(revision>=0),
 draft_revision bigint NOT NULL CHECK(draft_revision>=0 AND draft_revision<=revision),
 active_revision bigint CHECK(active_revision>0 AND active_revision<=draft_revision),
 publication_revision bigint CHECK(publication_revision>0 AND publication_revision<=revision),
 updated_at timestamptz NOT NULL,
 UNIQUE(tenant_id,country,code)
);
CREATE TABLE commerce.promotion_campaign_versions (
 campaign_id uuid NOT NULL REFERENCES commerce.promotion_campaign_heads(id),
 revision bigint NOT NULL CHECK(revision>0),
 terms jsonb NOT NULL CHECK(jsonb_typeof(terms)='object'),
 fingerprint text NOT NULL CHECK(fingerprint~'^[0-9a-f]{64}$'),
 created_by text NOT NULL CHECK(length(created_by)BETWEEN 1 AND 128),
 created_at timestamptz NOT NULL,
 PRIMARY KEY(campaign_id,revision)
);
ALTER TABLE commerce.promotion_campaign_heads ADD CONSTRAINT promotion_active_version_fk
 FOREIGN KEY(id,active_revision) REFERENCES commerce.promotion_campaign_versions(campaign_id,revision)
 DEFERRABLE INITIALLY DEFERRED;
CREATE TABLE commerce.promotion_campaign_commands (
 change_id text PRIMARY KEY CHECK(length(change_id)BETWEEN 1 AND 128),tenant_id uuid NOT NULL,country text NOT NULL,
 campaign_id uuid NOT NULL REFERENCES commerce.promotion_campaign_heads(id),
 action text NOT NULL CHECK(action IN('UPSERT','ACTIVATE','PAUSE')),
 fingerprint text NOT NULL CHECK(fingerprint~'^[0-9a-f]{64}$'),
 requested_by text NOT NULL,approved_by text NOT NULL,reason text NOT NULL,
 created_at timestamptz NOT NULL,
 CHECK(action='UPSERT' OR requested_by<>approved_by)
);
CREATE INDEX promotion_campaign_scope_page ON commerce.promotion_campaign_heads(tenant_id,country,id);
CREATE FUNCTION commerce.promotion_authority_immutable()RETURNS trigger
LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
 IF TG_TABLE_NAME<>'promotion_campaign_heads' OR TG_OP='DELETE' THEN
  RAISE EXCEPTION 'promotion authority history is immutable' USING ERRCODE='42501';
 END IF;
 IF ROW(NEW.id,NEW.tenant_id,NEW.country,NEW.code) IS DISTINCT FROM ROW(OLD.id,OLD.tenant_id,OLD.country,OLD.code)
 OR NEW.revision<>OLD.revision+1 THEN
  RAISE EXCEPTION 'promotion campaign scope and revision are immutable' USING ERRCODE='42501';
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER promotion_head_guard BEFORE UPDATE OR DELETE ON commerce.promotion_campaign_heads FOR EACH ROW EXECUTE FUNCTION commerce.promotion_authority_immutable();
CREATE TRIGGER promotion_version_guard BEFORE UPDATE OR DELETE ON commerce.promotion_campaign_versions FOR EACH ROW EXECUTE FUNCTION commerce.promotion_authority_immutable();
CREATE TRIGGER promotion_command_guard BEFORE UPDATE OR DELETE ON commerce.promotion_campaign_commands FOR EACH ROW EXECUTE FUNCTION commerce.promotion_authority_immutable();

CREATE FUNCTION commerce.promotion_authority_scope_lock()RETURNS trigger
LANGUAGE plpgsql SET search_path=pg_catalog AS $$
DECLARE scope_tenant uuid;scope_country text;
BEGIN
 IF TG_TABLE_NAME='promotion_campaign_heads' THEN scope_tenant:=NEW.tenant_id;scope_country:=NEW.country;
 ELSE SELECT tenant_id,country INTO STRICT scope_tenant,scope_country FROM commerce.promotion_campaign_heads WHERE id=NEW.campaign_id;
 END IF;
 PERFORM pg_advisory_xact_lock(hashtextextended('promotions:'||scope_tenant::text||':'||scope_country,0));
 RETURN NEW;
END $$;
CREATE TRIGGER promotion_source_lock BEFORE INSERT OR UPDATE ON commerce.promotion_campaign_heads FOR EACH ROW EXECUTE FUNCTION commerce.promotion_authority_scope_lock();
CREATE TRIGGER promotion_source_lock BEFORE INSERT ON commerce.promotion_campaign_versions FOR EACH ROW EXECUTE FUNCTION commerce.promotion_authority_scope_lock();
CREATE TRIGGER promotion_source_lock BEFORE INSERT ON commerce.promotion_campaign_commands FOR EACH ROW EXECUTE FUNCTION commerce.promotion_authority_scope_lock();

CREATE VIEW commerce.promotion_discount_authority WITH(security_barrier=true) AS
SELECT h.id AS campaign_id,h.tenant_id,h.country,h.code,h.publication_revision AS revision,v.revision AS draft_revision,v.terms,v.fingerprint,
 (v.terms->>'starts_at')::timestamptz AS starts_at,(v.terms->>'ends_at')::timestamptz AS ends_at
FROM commerce.promotion_campaign_heads h
JOIN commerce.promotion_campaign_versions v ON v.campaign_id=h.id AND v.revision=h.active_revision;
CREATE VIEW commerce.promotion_publication_scopes WITH(security_barrier=true) AS
 SELECT DISTINCT tenant_id,country FROM commerce.promotion_campaign_commands WHERE action='ACTIVATE';

-- First durable authorization uses database time after every preceding wait.
-- Exact original command replay never inserts again. A zero-effect terminal
-- refusal remains durable even after a campaign expires or is paused.
CREATE FUNCTION commerce.guard_promotion_checkout_authorization() RETURNS trigger
LANGUAGE plpgsql SET search_path=pg_catalog AS $$
DECLARE proof jsonb; requested_code text;
BEGIN
 IF NEW.state='CANCELLED' AND NEW.progress='{}'::jsonb AND NEW.next_attempt_at IS NULL THEN RETURN NEW; END IF;
 proof:=NEW.authorized_terms#>'{Quote,promotion_authority}';
 requested_code:=COALESCE(NEW.authorized_terms#>>'{Quote,promotion_code}','');
 IF requested_code='' AND (proof IS NULL OR proof='null'::jsonb) THEN RETURN NEW; END IF;
 PERFORM pg_advisory_xact_lock_shared(hashtextextended('promotions:'||NEW.tenant_id::text||':'||btrim(NEW.country::text),0));
 IF proof IS NULL OR proof='null'::jsonb THEN
  IF NOT EXISTS(SELECT 1 FROM commerce.promotion_publication_scopes p WHERE p.tenant_id=NEW.tenant_id AND p.country=NEW.country) THEN RETURN NEW; END IF;
 ELSE
  IF jsonb_typeof(proof)='object' AND EXISTS(
   SELECT 1 FROM commerce.promotion_discount_authority a
   WHERE a.tenant_id=NEW.tenant_id AND a.country=NEW.country AND a.code=requested_code
    AND a.campaign_id::text=proof->>'campaign_id'
    AND a.revision::text=proof->>'revision' AND a.draft_revision::text=proof->>'draft_revision'
    AND a.terms=proof->'terms' AND a.starts_at<=clock_timestamp() AND a.ends_at>clock_timestamp()
  ) THEN RETURN NEW; END IF;
 END IF;
 RAISE EXCEPTION 'promotion is no longer authorized for this new checkout'
  USING ERRCODE='23514',CONSTRAINT='promotion_authorization_current';
END $$;
CREATE TRIGGER promotion_checkout_authorization BEFORE INSERT ON commerce.checkout_place_intents
 FOR EACH ROW EXECUTE FUNCTION commerce.guard_promotion_checkout_authorization();
REVOKE ALL ON FUNCTION commerce.guard_promotion_checkout_authorization() FROM PUBLIC;
REVOKE ALL ON commerce.promotion_campaign_heads,commerce.promotion_campaign_versions,commerce.promotion_campaign_commands,commerce.promotion_discount_authority FROM PUBLIC;
REVOKE ALL ON commerce.promotion_publication_scopes FROM PUBLIC;
GRANT USAGE ON SCHEMA commerce TO planext4u_admin_runtime;
GRANT SELECT,INSERT,UPDATE ON commerce.promotion_campaign_heads TO planext4u_admin_runtime;
GRANT SELECT,INSERT ON commerce.promotion_campaign_versions,commerce.promotion_campaign_commands TO planext4u_admin_runtime;
GRANT SELECT ON commerce.promotion_discount_authority TO planext4u_admin_runtime,planext4u_commerce_runtime;
GRANT SELECT ON commerce.promotion_publication_scopes TO planext4u_admin_runtime,planext4u_commerce_runtime;
RESET ROLE;
