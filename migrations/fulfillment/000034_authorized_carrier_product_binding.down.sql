SET ROLE planext4u_fulfillment_owner;
LOCK TABLE fulfillment.carrier_product_binding_authorizations,fulfillment.carrier_product_authority_generations IN ACCESS EXCLUSIVE MODE;
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM fulfillment.carrier_product_binding_authorizations)
        OR EXISTS (SELECT 1 FROM fulfillment.carrier_product_authority_generations) THEN
        RAISE EXCEPTION 'cannot discard authorized carrier product custody';
    END IF;
END $$;
DROP FUNCTION fulfillment.read_verified_carrier_product_delivery(uuid,text,uuid,uuid,uuid,uuid,uuid,text);
DROP FUNCTION fulfillment.bind_authorized_carrier_product(uuid,text,uuid,uuid,uuid,uuid,bigint,text,uuid,text);
DROP FUNCTION fulfillment.carrier_product_generation_active(uuid,text,text,uuid);
DROP TABLE fulfillment.carrier_product_binding_authorizations;
DROP TABLE fulfillment.carrier_product_authority_generations;
RESET ROLE;
