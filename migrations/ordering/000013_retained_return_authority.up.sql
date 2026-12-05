SET ROLE planext4u_ordering_owner;
CREATE SEQUENCE ordering.return_source_sequence;
ALTER TABLE ordering.return_cases ADD COLUMN source_sequence bigint CHECK(source_sequence>0);
CREATE UNIQUE INDEX ordering_return_source_sequence ON ordering.return_cases(source_sequence) WHERE source_sequence IS NOT NULL;
GRANT USAGE,SELECT ON SEQUENCE ordering.return_source_sequence TO planext4u_ordering_runtime;
CREATE FUNCTION ordering.guard_return_source_sequence() RETURNS trigger
LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
 IF TG_OP='INSERT' THEN NEW.source_sequence:=nextval('ordering.return_source_sequence'); RETURN NEW; END IF;
 IF TG_OP='UPDATE' THEN IF NEW.id<>OLD.id OR NEW.order_id<>OLD.order_id THEN RAISE EXCEPTION 'return source is immutable'; END IF; END IF;
 IF (TG_OP='UPDATE' AND NEW.source_sequence IS DISTINCT FROM OLD.source_sequence) OR (TG_OP='DELETE' AND OLD.source_sequence IS NOT NULL) THEN
  RAISE EXCEPTION 'return admission sequence is immutable';
 END IF;
 IF TG_OP='DELETE' THEN RETURN OLD; END IF; RETURN NEW;
END $$;
CREATE TRIGGER return_source_sequence_guard BEFORE INSERT OR UPDATE OR DELETE ON ordering.return_cases FOR EACH ROW EXECUTE FUNCTION ordering.guard_return_source_sequence();
CREATE VIEW ordering.retained_catalog_sources AS
 SELECT o.id,o.tenant_id,o.country,o.customer_identity_id,o.status,o.checkout_snapshot,
 (SELECT min(t.created_at) FROM ordering.timeline_events t WHERE t.order_id=o.id AND t.status='COMPLETED') AS completed_at
 FROM ordering.orders o;
CREATE VIEW ordering.retained_return_sources AS
 SELECT r.id,r.order_id,o.tenant_id,o.country,o.customer_identity_id,r.status,r.lines,
 r.refund_amount_minor,r.currency,r.refund_reference,r.source_sequence,r.created_at,r.updated_at,c.completed_at AS compensation_completed_at
 FROM ordering.return_cases r JOIN ordering.orders o ON o.id=r.order_id
 LEFT JOIN ordering.return_compensations c ON c.return_id=r.id AND c.order_id=o.id
 AND c.tenant_id=o.tenant_id AND c.country=o.country AND c.customer_identity_id=o.customer_identity_id;
CREATE FUNCTION ordering.lock_retained_source_scope() RETURNS trigger
LANGUAGE plpgsql SET search_path=pg_catalog AS $$
DECLARE t uuid; c text; oid uuid;
BEGIN
 IF TG_TABLE_NAME='orders' THEN
  IF TG_OP='UPDATE' THEN IF NEW.tenant_id<>OLD.tenant_id OR NEW.country<>OLD.country OR NEW.customer_identity_id<>OLD.customer_identity_id THEN RAISE EXCEPTION 'order source scope is immutable'; END IF; END IF;
  IF TG_OP='DELETE' THEN t:=OLD.tenant_id;c:=OLD.country; ELSE t:=NEW.tenant_id;c:=NEW.country; END IF;
 ELSIF TG_TABLE_NAME='return_cases' OR TG_TABLE_NAME='timeline_events' THEN
  IF TG_OP='UPDATE' THEN IF NEW.order_id<>OLD.order_id THEN RAISE EXCEPTION 'order event source is immutable'; END IF; END IF;
  IF TG_OP='DELETE' THEN oid:=OLD.order_id; ELSE oid:=NEW.order_id; END IF;
  SELECT tenant_id,country INTO t,c FROM ordering.orders WHERE id=oid;
 ELSE
  IF TG_OP='UPDATE' THEN IF NEW.tenant_id<>OLD.tenant_id OR NEW.country<>OLD.country OR NEW.customer_identity_id<>OLD.customer_identity_id OR NEW.order_id<>OLD.order_id OR NEW.return_id<>OLD.return_id THEN RAISE EXCEPTION 'return compensation source scope is immutable'; END IF; END IF;
  IF TG_OP='DELETE' THEN t:=OLD.tenant_id;c:=OLD.country; ELSE t:=NEW.tenant_id;c:=NEW.country; END IF;
 END IF;
 IF t IS NOT NULL THEN PERFORM pg_advisory_xact_lock_shared(hashtextextended('franchise:'||t::text||':'||c,0)); END IF;
 IF TG_OP='DELETE' THEN RETURN OLD; END IF; RETURN NEW;
END $$;
CREATE TRIGGER a_retained_source_scope BEFORE INSERT OR UPDATE OR DELETE ON ordering.orders FOR EACH ROW EXECUTE FUNCTION ordering.lock_retained_source_scope();
CREATE TRIGGER a_retained_source_scope BEFORE INSERT OR UPDATE OR DELETE ON ordering.return_cases FOR EACH ROW EXECUTE FUNCTION ordering.lock_retained_source_scope();
CREATE TRIGGER a_retained_source_scope BEFORE INSERT OR UPDATE OR DELETE ON ordering.return_compensations FOR EACH ROW EXECUTE FUNCTION ordering.lock_retained_source_scope();
CREATE TRIGGER a_retained_source_scope BEFORE INSERT OR UPDATE OR DELETE ON ordering.timeline_events FOR EACH ROW EXECUTE FUNCTION ordering.lock_retained_source_scope();
GRANT USAGE ON SCHEMA ordering TO planext4u_admin_runtime;
GRANT SELECT ON ordering.retained_catalog_sources,ordering.retained_return_sources TO planext4u_admin_runtime;
COMMENT ON COLUMN ordering.return_cases.source_sequence IS 'Owner-issued admission sequence for new return cases. Historical NULLs are not reconstructed and require review.';
RESET ROLE;
