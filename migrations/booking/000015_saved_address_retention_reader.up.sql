SET ROLE planext4u_booking_owner;

-- Provider-actor replays are keyed to that actor, not to the customer.
CREATE INDEX saved_address_booking_replay_destination ON booking.idempotency_records
    (tenant_id,country,(response_payload #>> '{service_address,address_id}'))
    WHERE response_payload #>> '{service_address,address_id}' IS NOT NULL;
CREATE INDEX saved_address_booking_replay_wrapped_destination ON booking.idempotency_records
    (tenant_id,country,(response_payload #>> '{booking,service_address,address_id}'))
    WHERE response_payload #>> '{booking,service_address,address_id}' IS NOT NULL;

CREATE FUNCTION booking.saved_address_history_retained(p_tenant uuid,p_country text,p_subject uuid,p_addresses uuid[])
RETURNS boolean LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT cardinality(p_addresses)>1000
    OR EXISTS (SELECT 1 FROM booking.bookings
        WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=p_subject)
    OR EXISTS (SELECT 1 FROM booking.creation_intents
        WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=p_subject)
    OR EXISTS (SELECT 1 FROM booking.idempotency_records
        WHERE tenant_id=p_tenant AND country=p_country AND subject_id=p_subject)
    OR EXISTS (SELECT 1 FROM booking.idempotency_records
        WHERE tenant_id=p_tenant AND country=p_country
        AND response_payload #>> '{service_address,address_id}'=ANY(p_addresses::text[]))
    OR EXISTS (SELECT 1 FROM booking.idempotency_records
        WHERE tenant_id=p_tenant AND country=p_country
        AND response_payload #>> '{booking,service_address,address_id}'=ANY(p_addresses::text[]));
$$;
REVOKE ALL ON FUNCTION booking.saved_address_history_retained(uuid,text,uuid,uuid[]) FROM PUBLIC;
GRANT USAGE ON SCHEMA booking TO planext4u_commerce_owner;
GRANT EXECUTE ON FUNCTION booking.saved_address_history_retained(uuid,text,uuid,uuid[]) TO planext4u_commerce_owner;

CREATE FUNCTION booking.fence_saved_address_source()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF NOT commerce.saved_address_write_allowed(NEW.tenant_id,NEW.country,NEW.customer_identity_id) THEN
        RAISE SQLSTATE 'P4E02' USING MESSAGE='booking destination cannot be newly recorded';
    END IF;
    RETURN NEW;
END $$;
REVOKE ALL ON FUNCTION booking.fence_saved_address_source() FROM PUBLIC;
CREATE TRIGGER booking_creation_saved_address_scope_fence BEFORE INSERT ON booking.creation_intents
FOR EACH ROW EXECUTE FUNCTION booking.fence_saved_address_source();
CREATE TRIGGER booking_saved_address_scope_fence BEFORE INSERT ON booking.bookings
FOR EACH ROW EXECUTE FUNCTION booking.fence_saved_address_source();
RESET ROLE;
