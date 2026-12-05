SET ROLE planext4u_booking_owner;

CREATE OR REPLACE FUNCTION booking.saved_address_history_retained(p_tenant uuid,p_country text,p_subject uuid,p_addresses uuid[])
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

DROP FUNCTION booking.saved_address_closed_history(uuid,text,uuid,uuid[]);
DROP FUNCTION booking.saved_address_closed_history_fingerprint(uuid,text,uuid,uuid[]);
DROP INDEX booking.saved_address_booking_balance;
DROP INDEX booking.saved_address_booking_dispute;
DROP INDEX booking.saved_address_booking_timeline;
DROP INDEX booking.saved_address_booking_replay_wrapped_booking_exact;
DROP INDEX booking.saved_address_booking_replay_booking_exact;
DROP INDEX booking.saved_address_booking_replay_wrapped_address_exact;
DROP INDEX booking.saved_address_booking_replay_address_exact;
DROP INDEX booking.saved_address_booking_intent_requested_exact;
DROP INDEX booking.saved_address_booking_intent_destination_exact;
DROP INDEX booking.saved_address_booking_destination_exact;
RESET ROLE;
