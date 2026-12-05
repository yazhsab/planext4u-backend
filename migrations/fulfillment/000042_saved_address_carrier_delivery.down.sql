SET ROLE planext4u_fulfillment_owner;
SELECT pg_advisory_xact_lock(hashtextextended('saved-address-carrier-closure-v1',0));
-- The paired Commerce owner installs this narrow scalar before it can issue
-- irreversible carrier-history receipts. No source table grant is needed.
DO $$ DECLARE used boolean; BEGIN
    IF EXISTS (SELECT 1 FROM pg_proc p JOIN pg_namespace n ON n.oid=p.pronamespace
        WHERE n.nspname='commerce' AND p.proname='saved_address_carrier_history_used' AND p.pronargs=0 AND p.prokind='f') THEN
        EXECUTE 'SELECT commerce.saved_address_carrier_history_used()' INTO used;
        IF used IS DISTINCT FROM false THEN
            RAISE check_violation USING MESSAGE='saved address carrier history requires roll-forward repair';
        END IF;
    END IF;
END $$;
DROP FUNCTION fulfillment.saved_address_carrier_delivery_fingerprint(uuid,text,uuid,uuid,uuid,text,bigint,text,text,jsonb,timestamptz);
DROP FUNCTION fulfillment.saved_address_carrier_delivery_ready();
RESET ROLE;
