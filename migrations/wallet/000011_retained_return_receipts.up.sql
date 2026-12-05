SET ROLE planext4u_wallet_owner;
CREATE VIEW wallet.retained_point_receipts AS
 SELECT id,tenant_id,country,customer_identity_id,entry_type,category,source_reference,reverses_entry_id,delta_points,idempotency_key,created_at FROM wallet.ledger_entries;
CREATE VIEW wallet.retained_cash_receipts AS
 SELECT e.id,e.tenant_id,e.country,e.customer_identity_id,e.currency,e.entry_type,e.delta_minor,e.source_kind,e.source_reference,e.debit_entry_id,e.created_at,
 (SELECT count(*) FROM wallet.cash_commands c WHERE c.tenant_id=e.tenant_id AND c.country=e.country AND c.customer_identity_id=e.customer_identity_id AND c.result->>'id'=e.id::text) AS command_count,
 (SELECT min(c.idempotency_key) FROM wallet.cash_commands c WHERE c.tenant_id=e.tenant_id AND c.country=e.country AND c.customer_identity_id=e.customer_identity_id AND c.result->>'id'=e.id::text) AS command_key
 FROM wallet.cash_ledger_entries e;
CREATE FUNCTION wallet.lock_retained_source_scope() RETURNS trigger
LANGUAGE plpgsql SET search_path=pg_catalog AS $$
DECLARE t uuid; c text;
BEGIN
 IF TG_OP='UPDATE' THEN
  IF NEW.tenant_id<>OLD.tenant_id OR NEW.country<>OLD.country OR NEW.customer_identity_id<>OLD.customer_identity_id THEN RAISE EXCEPTION 'wallet source scope is immutable'; END IF;
 END IF;
 IF TG_OP='DELETE' THEN t:=OLD.tenant_id;c:=OLD.country; ELSE t:=NEW.tenant_id;c:=NEW.country; END IF;
 PERFORM pg_advisory_xact_lock_shared(hashtextextended('franchise:'||t::text||':'||c,0));
 IF TG_OP='DELETE' THEN RETURN OLD; END IF; RETURN NEW;
END $$;
CREATE TRIGGER a_retained_source_scope BEFORE INSERT OR UPDATE OR DELETE ON wallet.ledger_entries FOR EACH ROW EXECUTE FUNCTION wallet.lock_retained_source_scope();
CREATE TRIGGER a_retained_source_scope BEFORE INSERT OR UPDATE OR DELETE ON wallet.cash_ledger_entries FOR EACH ROW EXECUTE FUNCTION wallet.lock_retained_source_scope();
CREATE TRIGGER a_retained_source_scope BEFORE INSERT OR UPDATE OR DELETE ON wallet.cash_commands FOR EACH ROW EXECUTE FUNCTION wallet.lock_retained_source_scope();
CREATE TRIGGER a_retained_source_scope BEFORE INSERT OR UPDATE OR DELETE ON wallet.cash_accounts FOR EACH ROW EXECUTE FUNCTION wallet.lock_retained_source_scope();
CREATE TRIGGER a_retained_source_scope BEFORE INSERT OR UPDATE OR DELETE ON wallet.cash_topup_intents FOR EACH ROW EXECUTE FUNCTION wallet.lock_retained_source_scope();
GRANT SELECT ON wallet.retained_point_receipts,wallet.retained_cash_receipts TO planext4u_admin_runtime;
RESET ROLE;
