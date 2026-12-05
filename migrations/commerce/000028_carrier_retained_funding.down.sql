-- Serialize both binding and acknowledgment before checking either owner's
-- durable eligibility marker. A later refund-aware effect requires roll-forward repair.
SET ROLE planext4u_ordering_owner;
DO $$ DECLARE used boolean; BEGIN
    PERFORM pg_advisory_xact_lock(hashtextextended('carrier-checkout-funding-cohort-v1',0));
    IF to_regprocedure('ordering.carrier_retained_ack_used()') IS NOT NULL THEN
        EXECUTE 'SELECT ordering.carrier_retained_ack_used()' INTO used;
        IF used THEN RAISE check_violation USING MESSAGE='carrier retained funding history requires roll-forward repair'; END IF;
    END IF;
END $$;
SET ROLE planext4u_fulfillment_owner;
DO $$ DECLARE used boolean; BEGIN
    IF to_regprocedure('fulfillment.carrier_retained_funding_used()') IS NOT NULL THEN
        EXECUTE 'SELECT fulfillment.carrier_retained_funding_used()' INTO used;
        IF used THEN RAISE check_violation USING MESSAGE='carrier retained funding history requires roll-forward repair'; END IF;
    END IF;
END $$;
SET ROLE planext4u_commerce_owner;

DROP FUNCTION commerce.verify_carrier_checkout_retained_funding(uuid,text,uuid,uuid,jsonb,uuid);
DROP FUNCTION commerce.carrier_retained_funding_ready();
RESET ROLE;
