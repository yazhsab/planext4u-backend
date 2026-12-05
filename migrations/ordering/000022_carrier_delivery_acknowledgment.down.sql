SET ROLE planext4u_ordering_owner;
LOCK TABLE ordering.carrier_delivery_acknowledgments IN ACCESS EXCLUSIVE MODE;
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM ordering.carrier_delivery_acknowledgments) THEN
        RAISE EXCEPTION 'cannot discard carrier delivery acknowledgments';
    END IF;
END $$;
DROP FUNCTION ordering.prepare_carrier_delivery_ack(uuid,text,uuid,uuid,uuid,uuid,uuid,text,bigint);
DROP TABLE ordering.carrier_delivery_acknowledgments;
DROP FUNCTION ordering.require_carrier_delivery_transition();
DROP FUNCTION ordering.carrier_ack_siblings_sha256(uuid,uuid);
DROP FUNCTION ordering.carrier_ack_json_sha256(jsonb);
DROP FUNCTION ordering.lock_verified_carrier_binding_source(uuid,text,uuid,uuid,uuid,uuid,bigint,text,uuid,text);
DROP FUNCTION ordering.carrier_ready_state_sha256(jsonb,jsonb);
REVOKE USAGE ON SCHEMA ordering FROM planext4u_fulfillment_owner;
RESET ROLE;
