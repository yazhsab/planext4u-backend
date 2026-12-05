SET ROLE planext4u_payment_owner;
CREATE VIEW payment.retained_payment_sources AS
 SELECT p.id,p.tenant_id,p.country,p.customer_identity_id,p.order_reference,p.method,p.status,p.amount_minor,p.currency,p.cod_collected_minor,
 p.refund_amount_minor,
 EXISTS(SELECT 1 FROM payment.reconciliation_exceptions x WHERE x.payment_id=p.id AND x.resolved_at IS NULL) AS has_unresolved_exception
 FROM payment.payments p;
CREATE VIEW payment.retained_refund_receipts AS
 SELECT id,payment_id,tenant_id,country,customer_identity_id,allocation_id,amount_minor,currency,status,provider_refund_reference FROM payment.refund_allocations;
CREATE FUNCTION payment.lock_retained_source_scope() RETURNS trigger
LANGUAGE plpgsql SET search_path=pg_catalog AS $$
DECLARE t uuid; c text; pid uuid;
BEGIN
 IF TG_TABLE_NAME='reconciliation_exceptions' THEN
  IF TG_OP='UPDATE' THEN IF NEW.payment_id<>OLD.payment_id THEN RAISE EXCEPTION 'payment exception source is immutable'; END IF; END IF;
  IF TG_OP='DELETE' THEN pid:=OLD.payment_id; ELSE pid:=NEW.payment_id; END IF;
  SELECT tenant_id,country INTO t,c FROM payment.payments WHERE id=pid;
 ELSE
  IF TG_OP='UPDATE' THEN IF NEW.tenant_id<>OLD.tenant_id OR NEW.country<>OLD.country OR NEW.customer_identity_id<>OLD.customer_identity_id THEN RAISE EXCEPTION 'payment source scope is immutable'; END IF; END IF;
  IF TG_OP='DELETE' THEN t:=OLD.tenant_id;c:=OLD.country; ELSE t:=NEW.tenant_id;c:=NEW.country; END IF;
 END IF;
 IF t IS NOT NULL THEN PERFORM pg_advisory_xact_lock_shared(hashtextextended('franchise:'||t::text||':'||c,0)); END IF;
 IF TG_OP='DELETE' THEN RETURN OLD; END IF; RETURN NEW;
END $$;
CREATE TRIGGER a_retained_source_scope BEFORE INSERT OR UPDATE OR DELETE ON payment.payments FOR EACH ROW EXECUTE FUNCTION payment.lock_retained_source_scope();
CREATE TRIGGER a_retained_source_scope BEFORE INSERT OR UPDATE OR DELETE ON payment.refund_allocations FOR EACH ROW EXECUTE FUNCTION payment.lock_retained_source_scope();
CREATE TRIGGER a_retained_source_scope BEFORE INSERT OR UPDATE OR DELETE ON payment.reconciliation_exceptions FOR EACH ROW EXECUTE FUNCTION payment.lock_retained_source_scope();
GRANT USAGE ON SCHEMA payment TO planext4u_admin_runtime;
GRANT SELECT ON payment.retained_payment_sources,payment.retained_refund_receipts TO planext4u_admin_runtime;
RESET ROLE;
