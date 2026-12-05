SET ROLE planext4u_fulfillment_owner;

CREATE TABLE fulfillment.product_delivery_custody (
    tenant_id uuid NOT NULL,
    country text NOT NULL CHECK (country IN ('IN','NG')),
    order_id uuid NOT NULL,
    family text NOT NULL CHECK (family IN ('PLATFORM','CARRIER')),
    PRIMARY KEY (tenant_id,country,order_id)
);

CREATE TABLE fulfillment.carrier_product_bindings (
    id uuid PRIMARY KEY,
    tenant_id uuid NOT NULL,
    country text NOT NULL CHECK (country IN ('IN','NG')),
    customer_identity_id uuid NOT NULL,
    vendor_identity_id uuid NOT NULL,
    order_id uuid NOT NULL,
    shipment_id uuid,
    ordering_revision bigint NOT NULL CHECK (ordering_revision BETWEEN 1 AND 9007199254740991),
    authority_id text NOT NULL CHECK (authority_id ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'),
    generation_id uuid NOT NULL,
    consignment_reference text NOT NULL CHECK (consignment_reference ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'),
    payment_id uuid NOT NULL,
    payment_method text NOT NULL,
    captured_minor bigint NOT NULL CHECK (captured_minor BETWEEN 1 AND 9007199254740991),
    currency text NOT NULL,
    authorization_sha256 text NOT NULL CHECK (authorization_sha256 ~ '^[a-f0-9]{64}$'),
    bound_at timestamptz NOT NULL CHECK (isfinite(bound_at)),
    UNIQUE NULLS NOT DISTINCT (tenant_id,country,order_id,shipment_id),
    UNIQUE (tenant_id,country,order_id,vendor_identity_id),
    UNIQUE (authority_id,generation_id,consignment_reference),
    UNIQUE (id,authority_id,generation_id),
    CHECK ((country='IN' AND payment_method='RAZORPAY' AND currency='INR')
        OR (country='NG' AND payment_method='PAYSTACK' AND currency='NGN')),
    CHECK ('00000000-0000-0000-0000-000000000000'::uuid <> ALL (
        ARRAY[id,tenant_id,customer_identity_id,vendor_identity_id,order_id,generation_id,payment_id])),
    CHECK (shipment_id IS DISTINCT FROM '00000000-0000-0000-0000-000000000000'::uuid)
);

CREATE TABLE fulfillment.carrier_product_events (
    binding_id uuid NOT NULL,
    authority_id text NOT NULL,
    generation_id uuid NOT NULL,
    event_id text NOT NULL CHECK (event_id ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'),
    sequence bigint NOT NULL CHECK (sequence BETWEEN 1 AND 9007199254740991),
    stage text NOT NULL CHECK (stage IN ('CUSTODY_ACCEPTED','IN_TRANSIT','DELIVERED','EXCEPTION')),
    occurred_at timestamptz NOT NULL CHECK (isfinite(occurred_at)),
    issued_at timestamptz NOT NULL CHECK (isfinite(issued_at)),
    observed_at timestamptz NOT NULL CHECK (isfinite(observed_at)),
    body_sha256 text NOT NULL CHECK (body_sha256 ~ '^[a-f0-9]{64}$'),
    proof_reference text,
    proof_sha256 text,
    PRIMARY KEY (binding_id,sequence),
    UNIQUE (authority_id,generation_id,event_id),
    FOREIGN KEY (binding_id,authority_id,generation_id)
        REFERENCES fulfillment.carrier_product_bindings(id,authority_id,generation_id),
    CHECK (occurred_at<=issued_at AND issued_at BETWEEN observed_at-interval '5 minutes' AND observed_at+interval '30 seconds'),
    CHECK (CASE WHEN stage='DELIVERED' THEN
        (proof_reference ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$' AND proof_sha256 ~ '^[a-f0-9]{64}$') IS TRUE
        ELSE proof_reference IS NULL AND proof_sha256 IS NULL END)
);
CREATE UNIQUE INDEX carrier_product_proof_unique ON fulfillment.carrier_product_events(authority_id,generation_id,proof_reference)
    WHERE proof_reference IS NOT NULL;

-- The same order fence protects both directions. Existing Product delivery
-- rows remain authoritative for the platform-Rider family. An established
-- carrier binding cannot be silently converted into a platform assignment.
CREATE FUNCTION fulfillment.enforce_carrier_product_order_fence() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE order_lock bigint; expected_family text; stored_family text;
BEGIN
    IF TG_TABLE_NAME='delivery_tasks' THEN
        IF NEW.order_type<>'PRODUCT' OR NEW.country NOT IN ('IN','NG') THEN RETURN NEW; END IF;
    END IF;
    order_lock:=hashtextextended('saved-address-delivery:'||NEW.tenant_id::text||':'||NEW.country||':'||NEW.order_id::text,0);
    IF TG_TABLE_NAME='delivery_tasks' THEN
        expected_family:='PLATFORM';
        IF NOT pg_try_advisory_xact_lock_shared(order_lock) THEN
            RAISE SQLSTATE '40001' USING MESSAGE='product custody is busy';
        END IF;
    ELSE
        expected_family:='CARRIER';
        IF current_setting('transaction_isolation')<>'read committed' OR NOT pg_try_advisory_xact_lock(order_lock) THEN
            RAISE SQLSTATE '40001' USING MESSAGE='product custody is busy';
        END IF;
        -- Pre-migration platform history has no custody row. Inspect it in a
        -- fresh snapshot under the exclusive fence before creating a claim.
        IF EXISTS (SELECT 1 FROM fulfillment.delivery_tasks d WHERE d.tenant_id=NEW.tenant_id
            AND d.country=NEW.country AND d.order_id=NEW.order_id AND d.order_type='PRODUCT') THEN
            RAISE check_violation USING MESSAGE='product order has platform delivery custody';
        END IF;
        IF EXISTS (SELECT 1 FROM fulfillment.carrier_product_bindings b WHERE b.tenant_id=NEW.tenant_id
            AND b.country=NEW.country AND b.order_id=NEW.order_id AND (b.customer_identity_id<>NEW.customer_identity_id
                OR (b.shipment_id IS NULL)<>(NEW.shipment_id IS NULL))) THEN
            RAISE check_violation USING MESSAGE='carrier shipment scope conflicts with existing order custody';
        END IF;
    END IF;

    -- Unique insertion also observes a newly committed opposing claim when a
    -- SERIALIZABLE platform task still has a pre-binding MVCC snapshot.
    INSERT INTO fulfillment.product_delivery_custody(tenant_id,country,order_id,family)
        VALUES(NEW.tenant_id,NEW.country,NEW.order_id,expected_family) ON CONFLICT (tenant_id,country,order_id) DO NOTHING;
    SELECT family INTO stored_family FROM fulfillment.product_delivery_custody WHERE tenant_id=NEW.tenant_id
        AND country=NEW.country AND order_id=NEW.order_id;
    IF stored_family IS DISTINCT FROM expected_family THEN
        RAISE check_violation USING MESSAGE='product delivery custody is already assigned';
    END IF;
    RETURN NEW;
END $$;
REVOKE ALL ON FUNCTION fulfillment.enforce_carrier_product_order_fence() FROM PUBLIC;
CREATE TRIGGER carrier_product_binding_fence BEFORE INSERT ON fulfillment.carrier_product_bindings
    FOR EACH ROW EXECUTE FUNCTION fulfillment.enforce_carrier_product_order_fence();
CREATE TRIGGER carrier_product_task_fence BEFORE INSERT ON fulfillment.delivery_tasks
    FOR EACH ROW EXECUTE FUNCTION fulfillment.enforce_carrier_product_order_fence();
ALTER TABLE fulfillment.carrier_product_bindings ENABLE ALWAYS TRIGGER carrier_product_binding_fence;
ALTER TABLE fulfillment.delivery_tasks ENABLE ALWAYS TRIGGER carrier_product_task_fence;

CREATE FUNCTION fulfillment.enforce_carrier_product_event() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    binding fulfillment.carrier_product_bindings%ROWTYPE;
    previous fulfillment.carrier_product_events%ROWTYPE;
    previous_stage text;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' OR NOT pg_try_advisory_xact_lock(
        hashtextextended('carrier-product-event:'||NEW.binding_id::text,0)) THEN
        RAISE SQLSTATE '40001' USING MESSAGE='carrier event processing is busy';
    END IF;
    SELECT * INTO binding FROM fulfillment.carrier_product_bindings WHERE id=NEW.binding_id
        AND authority_id=NEW.authority_id AND generation_id=NEW.generation_id;
    IF NOT FOUND OR NOT EXISTS (SELECT 1 FROM fulfillment.product_delivery_custody c WHERE c.tenant_id=binding.tenant_id
        AND c.country=binding.country AND c.order_id=binding.order_id AND c.family='CARRIER')
        OR EXISTS (SELECT 1 FROM fulfillment.delivery_tasks d WHERE d.tenant_id=binding.tenant_id
        AND d.country=binding.country AND d.order_id=binding.order_id AND d.order_type='PRODUCT') THEN
        RAISE check_violation USING MESSAGE='carrier custody binding is unavailable';
    END IF;
    SELECT * INTO previous FROM fulfillment.carrier_product_events WHERE binding_id=NEW.binding_id ORDER BY sequence DESC LIMIT 1;
    previous_stage:=COALESCE(previous.stage,'BOUND');
    IF NEW.sequence<>COALESCE(previous.sequence,0)+1
       OR NEW.occurred_at<COALESCE(previous.occurred_at,binding.bound_at)
       OR NEW.observed_at<COALESCE(previous.observed_at,binding.bound_at)
       OR NOT (CASE previous_stage
            WHEN 'BOUND' THEN NEW.stage IN ('CUSTODY_ACCEPTED','EXCEPTION')
            WHEN 'CUSTODY_ACCEPTED' THEN NEW.stage IN ('IN_TRANSIT','DELIVERED','EXCEPTION')
            WHEN 'IN_TRANSIT' THEN NEW.stage IN ('DELIVERED','EXCEPTION')
            WHEN 'DELIVERED' THEN NEW.stage='EXCEPTION'
            ELSE false END) THEN
        RAISE check_violation USING MESSAGE='carrier event is out of order';
    END IF;
    RETURN NEW;
END $$;
REVOKE ALL ON FUNCTION fulfillment.enforce_carrier_product_event() FROM PUBLIC;
CREATE TRIGGER carrier_product_event_fence BEFORE INSERT ON fulfillment.carrier_product_events
    FOR EACH ROW EXECUTE FUNCTION fulfillment.enforce_carrier_product_event();
ALTER TABLE fulfillment.carrier_product_events ENABLE ALWAYS TRIGGER carrier_product_event_fence;

CREATE FUNCTION fulfillment.reject_carrier_product_history_mutation() RETURNS trigger
LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
    RAISE check_violation USING MESSAGE='carrier custody history is immutable';
END $$;
REVOKE ALL ON FUNCTION fulfillment.reject_carrier_product_history_mutation() FROM PUBLIC;
CREATE TRIGGER product_delivery_custody_immutable BEFORE UPDATE OR DELETE ON fulfillment.product_delivery_custody
    FOR EACH ROW EXECUTE FUNCTION fulfillment.reject_carrier_product_history_mutation();
CREATE TRIGGER product_delivery_custody_no_truncate BEFORE TRUNCATE ON fulfillment.product_delivery_custody
    FOR EACH STATEMENT EXECUTE FUNCTION fulfillment.reject_carrier_product_history_mutation();
CREATE TRIGGER carrier_product_bindings_immutable BEFORE UPDATE OR DELETE ON fulfillment.carrier_product_bindings
    FOR EACH ROW EXECUTE FUNCTION fulfillment.reject_carrier_product_history_mutation();
CREATE TRIGGER carrier_product_events_immutable BEFORE UPDATE OR DELETE ON fulfillment.carrier_product_events
    FOR EACH ROW EXECUTE FUNCTION fulfillment.reject_carrier_product_history_mutation();
CREATE TRIGGER carrier_product_bindings_no_truncate BEFORE TRUNCATE ON fulfillment.carrier_product_bindings
    FOR EACH STATEMENT EXECUTE FUNCTION fulfillment.reject_carrier_product_history_mutation();
CREATE TRIGGER carrier_product_events_no_truncate BEFORE TRUNCATE ON fulfillment.carrier_product_events
    FOR EACH STATEMENT EXECUTE FUNCTION fulfillment.reject_carrier_product_history_mutation();
ALTER TABLE fulfillment.carrier_product_bindings ENABLE ALWAYS TRIGGER carrier_product_bindings_immutable;
ALTER TABLE fulfillment.carrier_product_events ENABLE ALWAYS TRIGGER carrier_product_events_immutable;
ALTER TABLE fulfillment.carrier_product_bindings ENABLE ALWAYS TRIGGER carrier_product_bindings_no_truncate;
ALTER TABLE fulfillment.carrier_product_events ENABLE ALWAYS TRIGGER carrier_product_events_no_truncate;
ALTER TABLE fulfillment.product_delivery_custody ENABLE ALWAYS TRIGGER product_delivery_custody_immutable;
ALTER TABLE fulfillment.product_delivery_custody ENABLE ALWAYS TRIGGER product_delivery_custody_no_truncate;
REVOKE ALL ON fulfillment.product_delivery_custody,fulfillment.carrier_product_bindings,fulfillment.carrier_product_events FROM PUBLIC;
GRANT SELECT,INSERT ON fulfillment.carrier_product_bindings,fulfillment.carrier_product_events TO planext4u_fulfillment_runtime;
COMMENT ON TABLE fulfillment.carrier_product_events IS 'Authenticated carrier observations only. A DELIVERED observation does not acknowledge Ordering completion.';
RESET ROLE;
