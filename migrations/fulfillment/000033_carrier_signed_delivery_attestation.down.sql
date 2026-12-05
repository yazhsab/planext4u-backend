SET ROLE planext4u_fulfillment_owner;
LOCK TABLE fulfillment.carrier_signed_delivery_attestations IN ACCESS EXCLUSIVE MODE;
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM fulfillment.carrier_signed_delivery_attestations) THEN
        RAISE EXCEPTION 'cannot discard authenticated carrier delivery evidence';
    END IF;
END $$;
DROP FUNCTION fulfillment.read_attested_carrier_product_delivery(uuid,text,uuid,uuid,uuid,uuid,uuid,text);
DROP FUNCTION fulfillment.attest_signed_carrier_product_delivery(uuid,text,uuid,text,uuid,text,text,bigint,timestamptz,timestamptz,text,text,text,text);
DROP TABLE fulfillment.carrier_signed_delivery_attestations;
REVOKE USAGE ON SCHEMA fulfillment FROM planext4u_carrier_callback_runtime,planext4u_ordering_owner;
RESET ROLE;
