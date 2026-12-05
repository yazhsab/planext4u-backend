SET ROLE planext4u_commerce_owner;
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM commerce.checkout_place_intents) THEN
        RAISE EXCEPTION 'checkout placement authority/history cannot be discarded; reconcile and archive it before rollback';
    END IF;
END $$;
DROP TABLE commerce.checkout_place_intents;
RESET ROLE;
