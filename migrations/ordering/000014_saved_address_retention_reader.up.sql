SET ROLE planext4u_ordering_owner;

CREATE FUNCTION ordering.saved_address_history_retained(p_tenant uuid,p_country text,p_subject uuid)
RETURNS boolean LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT EXISTS (SELECT 1 FROM ordering.orders
        WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=p_subject)
    OR EXISTS (SELECT 1 FROM ordering.idempotency_records
        WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=p_subject);
$$;
REVOKE ALL ON FUNCTION ordering.saved_address_history_retained(uuid,text,uuid) FROM PUBLIC;
GRANT USAGE ON SCHEMA ordering TO planext4u_commerce_owner;
GRANT EXECUTE ON FUNCTION ordering.saved_address_history_retained(uuid,text,uuid) TO planext4u_commerce_owner;

CREATE FUNCTION ordering.fence_saved_address_source()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF NOT commerce.saved_address_write_allowed(NEW.tenant_id,NEW.country,NEW.customer_identity_id) THEN
        RAISE SQLSTATE 'P4E02' USING MESSAGE='order destination cannot be newly recorded';
    END IF;
    RETURN NEW;
END $$;
REVOKE ALL ON FUNCTION ordering.fence_saved_address_source() FROM PUBLIC;
CREATE TRIGGER order_saved_address_scope_fence BEFORE INSERT ON ordering.orders
FOR EACH ROW EXECUTE FUNCTION ordering.fence_saved_address_source();
RESET ROLE;
