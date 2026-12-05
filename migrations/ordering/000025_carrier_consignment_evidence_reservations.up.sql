SET ROLE planext4u_ordering_owner;

-- A reserved provider observation does not create or authorize a binding.
-- Future admission must authenticate the signed receipt and the separate
-- four-eyes decision before its narrowly scoped owner transaction begins.
CREATE TABLE ordering.carrier_consignment_evidence_reservations (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id uuid NOT NULL,
    country text NOT NULL CHECK (country IN ('IN','NG')),
    customer_identity_id uuid NOT NULL,
    vendor_identity_id uuid NOT NULL,
    order_id uuid NOT NULL REFERENCES ordering.orders(id),
    shipment_id uuid REFERENCES ordering.shipments(id),
    ordering_revision bigint NOT NULL CHECK (ordering_revision BETWEEN 1 AND 9007199254740991),
    authority_id text NOT NULL CHECK (authority_id ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'),
    generation_id uuid NOT NULL,
    consignment_reference text NOT NULL CHECK (consignment_reference ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'),
    evidence_reference text NOT NULL CHECK (evidence_reference ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'),
    provider_record_sha256 text NOT NULL CHECK (provider_record_sha256 ~ '^[a-f0-9]{64}$' AND provider_record_sha256<>repeat('0',64)),
    attestation_sha256 text NOT NULL CHECK (attestation_sha256 ~ '^[a-f0-9]{64}$' AND attestation_sha256<>repeat('0',64)),
    verification_key_sha256 text NOT NULL CHECK (verification_key_sha256 ~ '^[a-f0-9]{64}$' AND verification_key_sha256<>repeat('0',64)),
    issued_at timestamptz NOT NULL CHECK (isfinite(issued_at)),
    expires_at timestamptz NOT NULL CHECK (isfinite(expires_at) AND expires_at>issued_at AND expires_at-issued_at<=interval '5 minutes'),
    reserved_at timestamptz NOT NULL CHECK (isfinite(reserved_at) AND reserved_at>=issued_at AND reserved_at<expires_at),
    UNIQUE NULLS NOT DISTINCT (tenant_id,country,order_id,shipment_id,ordering_revision),
    UNIQUE (authority_id,generation_id,consignment_reference),
    UNIQUE (authority_id,generation_id,evidence_reference),
    CHECK ('00000000-0000-0000-0000-000000000000'::uuid<>ALL (
        ARRAY[id,tenant_id,customer_identity_id,vendor_identity_id,order_id,generation_id])),
    CHECK (shipment_id IS DISTINCT FROM '00000000-0000-0000-0000-000000000000'::uuid)
);
REVOKE ALL ON ordering.carrier_consignment_evidence_reservations FROM PUBLIC;

CREATE FUNCTION ordering.guard_carrier_consignment_evidence_reservation() RETURNS trigger
LANGUAGE plpgsql SET search_path=pg_catalog AS $$
DECLARE
    source ordering.orders%ROWTYPE;
    part ordering.shipments%ROWTYPE;
    snapshot jsonb;
    currency text;
    method text;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' THEN
        RAISE check_violation USING MESSAGE='carrier evidence reservation requires current source rows';
    END IF;
    SELECT o.* INTO source FROM ordering.orders o WHERE (o.id,o.tenant_id,o.country,o.customer_identity_id)
        =(NEW.order_id,NEW.tenant_id,NEW.country::char(2),NEW.customer_identity_id) FOR UPDATE NOWAIT;
    IF NOT FOUND THEN RAISE check_violation USING MESSAGE='carrier evidence order scope does not match'; END IF;
    snapshot:=source.checkout_snapshot;
    currency:=CASE NEW.country WHEN 'IN' THEN 'INR' WHEN 'NG' THEN 'NGN' END;
    method:=CASE NEW.country WHEN 'IN' THEN 'RAZORPAY' WHEN 'NG' THEN 'PAYSTACK' END;
    IF (source.status IN ('PLACED','ACCEPTED','PACKING','READY_FOR_HANDOVER')
        AND source.state_snapshot->>'id'=NEW.order_id::text AND source.state_snapshot->>'status'=source.status
        AND source.state_snapshot->'revision'=to_jsonb(source.revision) AND source.state_snapshot->'snapshot'=snapshot
        AND NOT (source.state_snapshot ?| ARRAY['return','returns','proof'])
        AND (NOT snapshot?'fulfillment_mode' OR snapshot->>'fulfillment_mode'='STANDARD')
        AND NOT (snapshot ?| ARRAY['qcommerce_route','cash_tender'])
        AND ordering.saved_address_shipment_minor(snapshot->'wallet_applied',currency)=0
        AND ordering.saved_address_shipment_minor(snapshot->'total',currency)>0 AND snapshot->>'payment_method'=method
        AND snapshot->>'payment_id' ~ '^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$'
        AND snapshot->>'payment_id'<>'00000000-0000-0000-0000-000000000000'
        AND snapshot->>'checkout_reference' ~ '^checkout-[a-f0-9]{16}$'
        AND jsonb_typeof(snapshot->'lines')='array') IS NOT TRUE
    THEN RAISE check_violation USING MESSAGE='carrier evidence requires a standard hosted checkout source'; END IF;
    IF jsonb_array_length(snapshot->'lines') NOT BETWEEN 1 AND 250 THEN
        RAISE check_violation USING MESSAGE='carrier evidence checkout source is out of bounds';
    END IF;

    IF NEW.shipment_id IS NULL THEN
        IF source.status<>'READY_FOR_HANDOVER' OR source.revision<>NEW.ordering_revision OR source.state_snapshot?'shipments'
            OR EXISTS (SELECT 1 FROM ordering.shipments s WHERE s.order_id=NEW.order_id)
            OR EXISTS (SELECT 1 FROM jsonb_array_elements(snapshot->'lines') l WHERE l->>'vendor_id' IS DISTINCT FROM NEW.vendor_identity_id::text)
        THEN RAISE check_violation USING MESSAGE='carrier evidence does not identify the current merchant order'; END IF;
    ELSE
        SELECT s.* INTO part FROM ordering.shipments s WHERE
            (s.id,s.order_id,s.tenant_id,s.country,s.customer_identity_id,s.vendor_identity_id,s.revision,s.status)
            =(NEW.shipment_id,NEW.order_id,NEW.tenant_id,NEW.country::char(2),NEW.customer_identity_id,
              NEW.vendor_identity_id,NEW.ordering_revision,'READY_FOR_HANDOVER') FOR UPDATE NOWAIT;
        IF NOT FOUND OR jsonb_typeof(source.state_snapshot->'shipments') IS DISTINCT FROM 'array' THEN
            RAISE check_violation USING MESSAGE='carrier evidence does not identify the current merchant shipment';
        END IF;
        IF (jsonb_array_length(source.state_snapshot->'shipments') BETWEEN 2 AND 250
            AND part.state_snapshot->>'id'=NEW.shipment_id::text AND part.state_snapshot->>'vendor_id'=NEW.vendor_identity_id::text
            AND part.state_snapshot->>'status'='READY_FOR_HANDOVER' AND part.state_snapshot->'revision'=to_jsonb(NEW.ordering_revision)
            AND NOT (part.state_snapshot ?| ARRAY['proof','refund_state','cash_wallet_applied'])
            AND part.state_snapshot->'lines'=(SELECT jsonb_agg(line ORDER BY ordinal)
                FROM jsonb_array_elements(snapshot->'lines') WITH ORDINALITY AS owned(line,ordinal)
                WHERE line->>'vendor_id'=NEW.vendor_identity_id::text)
            AND (SELECT count(*)=1 FROM jsonb_array_elements(source.state_snapshot->'shipments') e WHERE e=part.state_snapshot)) IS NOT TRUE
        THEN RAISE check_violation USING MESSAGE='carrier evidence shipment snapshot does not match'; END IF;
    END IF;
    NEW.id:=gen_random_uuid();
    NEW.reserved_at:=clock_timestamp();
    RETURN NEW;
END $$;
REVOKE ALL ON FUNCTION ordering.guard_carrier_consignment_evidence_reservation() FROM PUBLIC;
CREATE TRIGGER carrier_consignment_evidence_source_guard BEFORE INSERT ON ordering.carrier_consignment_evidence_reservations
    FOR EACH ROW EXECUTE FUNCTION ordering.guard_carrier_consignment_evidence_reservation();
ALTER TABLE ordering.carrier_consignment_evidence_reservations ENABLE ALWAYS TRIGGER carrier_consignment_evidence_source_guard;
CREATE TRIGGER carrier_consignment_evidence_immutable BEFORE UPDATE OR DELETE OR TRUNCATE ON ordering.carrier_consignment_evidence_reservations
    FOR EACH STATEMENT EXECUTE FUNCTION ordering.reject_carrier_product_authority_mutation();
ALTER TABLE ordering.carrier_consignment_evidence_reservations ENABLE ALWAYS TRIGGER carrier_consignment_evidence_immutable;

-- This relation records provenance for a future atomic governed writer. Its
-- rows do not by themselves prove that an independent decision was executed.
CREATE TABLE ordering.carrier_consignment_governance_receipts (
    change_id text PRIMARY KEY CHECK (change_id ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{15,127}$'),
    reservation_id uuid NOT NULL UNIQUE REFERENCES ordering.carrier_consignment_evidence_reservations(id),
    approval_id uuid NOT NULL UNIQUE REFERENCES ordering.carrier_product_custody_authorizations(id),
    requested_by uuid NOT NULL,
    approved_by uuid NOT NULL,
    recorded_at timestamptz NOT NULL CHECK (isfinite(recorded_at)),
    CHECK (requested_by<>approved_by AND '00000000-0000-0000-0000-000000000000'::uuid<>ALL (ARRAY[requested_by,approved_by]))
);
REVOKE ALL ON ordering.carrier_consignment_governance_receipts FROM PUBLIC;

CREATE FUNCTION ordering.guard_carrier_consignment_governance_receipt() RETURNS trigger
LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
    NEW.recorded_at:=clock_timestamp();
    IF NOT EXISTS (
        SELECT 1 FROM ordering.carrier_consignment_evidence_reservations r
        JOIN ordering.carrier_product_custody_authorizations a ON a.id=NEW.approval_id
        WHERE r.id=NEW.reservation_id
          AND (r.tenant_id,r.country,r.customer_identity_id,r.vendor_identity_id,r.order_id,r.ordering_revision,
               r.authority_id,r.generation_id,r.consignment_reference,r.attestation_sha256)
             =(a.tenant_id,a.country,a.customer_identity_id,a.vendor_identity_id,a.order_id,a.ordering_revision,
               a.authority_id,a.generation_id,a.consignment_reference,a.attestation_sha256)
          AND r.shipment_id IS NOT DISTINCT FROM a.shipment_id AND a.approved_by=NEW.approved_by
          AND a.approved_at>=r.reserved_at AND a.approved_at<=NEW.recorded_at
          AND NEW.recorded_at<r.expires_at AND a.expires_at<=r.expires_at
    ) THEN RAISE check_violation USING MESSAGE='carrier approval does not match the reserved evidence'; END IF;
    RETURN NEW;
END $$;
REVOKE ALL ON FUNCTION ordering.guard_carrier_consignment_governance_receipt() FROM PUBLIC;
CREATE TRIGGER carrier_consignment_governance_source_guard BEFORE INSERT ON ordering.carrier_consignment_governance_receipts
    FOR EACH ROW EXECUTE FUNCTION ordering.guard_carrier_consignment_governance_receipt();
ALTER TABLE ordering.carrier_consignment_governance_receipts ENABLE ALWAYS TRIGGER carrier_consignment_governance_source_guard;
CREATE TRIGGER carrier_consignment_governance_immutable BEFORE UPDATE OR DELETE OR TRUNCATE ON ordering.carrier_consignment_governance_receipts
    FOR EACH STATEMENT EXECUTE FUNCTION ordering.reject_carrier_product_authority_mutation();
ALTER TABLE ordering.carrier_consignment_governance_receipts ENABLE ALWAYS TRIGGER carrier_consignment_governance_immutable;

COMMENT ON TABLE ordering.carrier_consignment_evidence_reservations
    IS 'Owner-only reservation of an exact provider observation. Runtime admission and live cross-owner approval are separate.';
COMMENT ON TABLE ordering.carrier_consignment_governance_receipts
    IS 'Owner-only provenance constraints for a future independent decision. No runtime authoring grant.';
RESET ROLE;
