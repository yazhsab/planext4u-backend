SET ROLE planext4u_ordering_owner;

SELECT pg_advisory_xact_lock(hashtextextended('saved-address-cash-shipped-schema-v24',0));

DO $$ BEGIN
    IF EXISTS (SELECT FROM pg_proc p JOIN pg_namespace n ON n.oid=p.pronamespace
        WHERE n.nspname='commerce' AND p.proname='saved_address_cash_shipped_product_fingerprint') THEN
        RAISE EXCEPTION 'cash shipped product restore authority is still installed';
    END IF;
END $$;
DROP FUNCTION ordering.saved_address_cash_shipped_product_history(uuid,text,uuid,timestamptz);
DROP FUNCTION ordering.saved_address_standard_cash_product_shipments(ordering.orders,timestamptz,jsonb);
DROP FUNCTION ordering.saved_address_cash_shipment_tender(jsonb);
DROP FUNCTION ordering.saved_address_cash_shipment_allocate(numeric,numeric[]);
RESET ROLE;
